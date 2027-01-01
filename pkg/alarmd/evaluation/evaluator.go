// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package evaluation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/trigger"
)

// Limits is what the evaluator is bounded by beyond what each request says
// of itself. How many records one series may carry is not here; see
// commonPrimaryRecords.
type Limits struct {
	MaxLevels uint64
	Trigger   trigger.EvaluationLimitsV2
}

type Evaluator struct {
	detect  *detect.Evaluator
	limits  Limits
	samples *observability.SeriesSampler
	// lookups and observeAttribution serve global business Plans: the host
	// cache and the cluster mapping an event is attributed through, and the
	// counter of where each attribution came from. Any may be nil; a nil
	// cache answers for nothing it would have held.
	lookups            admission.BusinessLookups
	observeAttribution func(source string)
	// observeSnapshot hears each detection snapshot an event carries: its
	// named outputs' states and whether it was truncated (WithDetectionSnapshots).
	observeSnapshot func(states []string, result string)
	// observeRecoveryHeld hears the recovery windows undecided rounds held
	// in one Level's walk (WithMultiDetectRecoveryHeld).
	observeRecoveryHeld func(end, inside uint32)
	// observePartialUnavailable hears, per record of a provable PARTIAL
	// round, the Levels whose point crossed short of their trigger and was
	// written as a hole (partialRoundFacts).
	observePartialUnavailable func(levels uint32)
	// observeUndecided hears each undecided round of an item detected over
	// several inputs, by why (WithMultiDetectUndecided).
	observeUndecided func(reason observability.MultiDetectUndecidedReason)
	// rebuildGuardWindow makes the first record build its own window instead
	// of taking the guard's. It exists for the tests that hold the two to the
	// same result, and only they set it: no constructor, option or
	// configuration may, because production setting it would put the second
	// window build back and gain nothing.
	rebuildGuardWindow bool
	// liveness is asked, before a Level ends on no data, whether its source
	// is alive (WithSourceLiveness); nil ends on no data as configured.
	liveness sourceliveness.Judge
}

// WithSourceLiveness is the Evaluator asking judge, before a Level of a
// present series ends on no data, whether the Plan's source is alive. The
// worker asks the same judge for an absent series' end.
func (e *Evaluator) WithSourceLiveness(judge sourceliveness.Judge) *Evaluator {
	if e != nil {
		e.liveness = judge
	}
	return e
}

// WithBusinessAttribution gives the evaluator what a global business Plan's
// events are attributed through: the host cache and the cluster mapping,
// read when the event is built, and a callback counting each attribution by
// its source.
func (e *Evaluator) WithBusinessAttribution(lookups admission.BusinessLookups, observe func(source string)) *Evaluator {
	if e != nil {
		e.lookups, e.observeAttribution = lookups, observe
	}
	return e
}

// WithDetectionSnapshots has every detection snapshot an event was to carry
// heard by observe, once per event built: its named outputs' states, and
// its result - whole, truncated to its bound, or dropped and the event sent
// without it (contract.DetectionSnapshotResults). Nil hears nothing.
func (e *Evaluator) WithDetectionSnapshots(observe func(states []string, result string)) *Evaluator {
	if e != nil {
		e.observeSnapshot = observe
	}
	return e
}

// WithMultiDetectRecoveryHeld has the recovery windows undecided rounds held
// heard by observe, once per Level of an item detected over several inputs
// whose walk held any: those ending on an undecided round (end) and those
// holding one within (inside). Heard where the walk is read rather than
// carried on the series' result, which every series of a Slot keeps until
// it ends. Nil hears nothing.
// WithRealtimePartialUnavailableLevels has the Levels of a provable PARTIAL
// round whose point crossed short of their trigger, written as a hole rather
// than an anomaly (016 B3b, the second way), heard by observe, per record.
// Nil hears nothing.
func (e *Evaluator) WithRealtimePartialUnavailableLevels(observe func(levels uint32)) *Evaluator {
	if e != nil {
		e.observePartialUnavailable = observe
	}
	return e
}

func (e *Evaluator) WithMultiDetectRecoveryHeld(observe func(end, inside uint32)) *Evaluator {
	if e != nil {
		e.observeRecoveryHeld = observe
	}
	return e
}

// WithMultiDetectUndecided has each round of an item detected over several
// inputs that could not be decided heard by observe, once per series
// whatever its Levels - the Levels share their inputs, and an input with
// nothing to judge at the round - not read, or read without the series -
// leaves every Level undecided alike - by why: an input not read whole - PARTIAL, or not read at all - or,
// with every input whole, one holding nothing of the series. Nil hears
// nothing.
func (e *Evaluator) WithMultiDetectUndecided(observe func(reason observability.MultiDetectUndecidedReason)) *Evaluator {
	if e != nil {
		e.observeUndecided = observe
	}
	return e
}

// attributeBusiness files a global business Plan's event under the business
// it is about. It runs where the event is built, once per event, so a
// threshold event and a no-data event take the same reading of the same
// configuration.
func (e *Evaluator) attributeBusiness(event *contract.TriggerEventV1, plan *strategy.CompiledPlan) {
	if event == nil {
		return
	}
	attribution, global := e.businessAttribution(plan, event.TenantID, event.BusinessID, event.RecordRef.Dimensions)
	if !global {
		return
	}
	event.AttributedBusinessID = attribution.BusinessID
	if e.observeAttribution != nil {
		e.observeAttribution(attribution.Source)
	}
}

// businessAttribution is the business a global business Plan's record with
// these alert dimensions is about (admission.AttributeBusiness), and false
// for every other Plan: the one reading an event and a no-data end entry
// both take.
func (e *Evaluator) businessAttribution(plan *strategy.CompiledPlan, tenantID, businessID string,
	dimensions map[string]json.RawMessage) (admission.BusinessAttribution, bool) {
	if !plan.GlobalBusiness() {
		return admission.BusinessAttribution{}, false
	}
	return admission.AttributeBusiness(plan.TargetPlan(), plan.Projection().DimensionFields, businessID, dimensions,
		e.lookups.For(tenantID)), true
}

func New(detector *detect.Evaluator, limits Limits) (*Evaluator, error) {
	if detector == nil || limits.MaxLevels == 0 {
		return nil, errors.New("alarmd evaluation: evaluator and positive limits are required")
	}
	return &Evaluator{detect: detector, limits: limits}, nil
}

func (e *Evaluator) Evaluate(ctx context.Context, request execution.EvaluationRequest) (execution.EvaluationResult, error) {
	if e == nil || len(request.Inputs) == 0 {
		return execution.EvaluationResult{}, errors.New("alarmd evaluation: invalid or over-budget request")
	}
	plan, err := e.evaluateSeriesWith(ctx, request.Header, request.Inputs, request.State, request.Gaps, request.OpenAlerts, request.HostOverlay, request.NamedOutputs, request.AbsenceHeld)
	if err != nil {
		return execution.EvaluationResult{}, err
	}
	result := execution.EvaluationResult{Contract: request.Header.Contract, Plans: []execution.PlanEvaluationResult{plan},
		Result: observability.ResultSuccess, ReasonCode: observability.ReasonNone}
	switch plan.Disposition {
	case execution.PlanDecided:
	case execution.PlanDecidedDegraded, execution.PlanUnavailable, execution.PlanReadinessGap:
		result.Result, result.ReasonCode = observability.ResultDegraded, plan.ReasonCode
		result.ReasonCarried, result.ReasonOrigin = plan.ReasonCarried, plan.ReasonOrigin
		// A Plan degraded by a Level that ended TERMINAL reports TERMINAL in
		// the aggregate, whatever its disposition says. That is the contract's
		// rule and not a second opinion about it: a localized terminal outcome
		// sets the expected aggregate to TERMINAL there, and a Plan reporting
		// DEGRADED beside one was refused for disagreeing with itself.
		for _, outcome := range plan.LevelOutcomes {
			if outcome.Outcome == execution.LevelOutcomeTerminal {
				result.Result = observability.Result(observability.ResultTerminal)
				break
			}
		}
	case execution.PlanTerminal:
		result.Result, result.ReasonCode = observability.ResultTerminal, plan.ReasonCode
	case execution.PlanRetryPending:
		result.Result, result.ReasonCode = observability.ResultRetrying, plan.ReasonCode
	default:
		return execution.EvaluationResult{}, errors.New("alarmd evaluation: invalid named-input Plan result")
	}
	return result, nil
}

// planGapRecoveryMutation is this Slot's recovery of the Plan's marker, for a
// Slot that evaluated series. The gate is what a series-bearing Slot has to
// show for itself: a state mutation, meaning at least one series carried its
// round forward, or a round whose loads and inputs were whole though its
// Levels froze for their own histories (wholeRound). A Slot with no series at
// all never reaches here at all -- the worker's Slot wrap-up decides that one,
// on the Plan's inputs being whole.
//
// The arithmetic is not repeated here. Both callers ask
// execution.PlanGapRecoveryMutation, so "how far does one healthy Slot move a
// warmup count" has one definition.
func planGapRecoveryMutation(
	request execution.EvaluationRequest,
	due execution.DuePlan,
	hasStateMutation bool,
) (*execution.PlanGapMutation, error) {
	if !hasStateMutation {
		return nil, nil
	}
	return execution.PlanGapRecoveryMutation(request.Header.Contract, due, request.Gaps)
}

// wholeRound says the round, under the Plan's gap marker, proposes no guard
// of its own for due: every input it read for the Plan came back whole, none
// completed empty where a point was asked (execution.RoundGapScopeReasons,
// the guards the worker opens for a round short of one, over the Plan or one
// of its Levels - the inputs cover its Levels exactly). A Level of such a
// round that still could not compare - a ring ratio whose previous minute is
// 0, which its history loader drops - froze for its own history, which is no
// unknown round of the marker's: the marker guards the round whose input did
// not come back, and windows are cut by time
// (execution.PlanGapRecoveryMutation). Without a marker there is nothing it
// recovers or hands over, and it is not asked.
func wholeRound(inputs []execution.SeriesEvaluationInputRequest, due execution.DuePlan, gaps execution.GapLoadResult) bool {
	if gap, found := gaps.Find(due.GapIdentity()); !found || gap.Status != execution.GapFound {
		return false
	}
	var bindings []execution.NamedInputBinding
	for _, input := range inputs {
		bindings = append(bindings, input.Inputs...)
	}
	return len(execution.RoundGapScopeReasons(bindings, due.Identity)) == 0
}

// markerHandedOver is the Levels whose guard the Plan's gap marker holds and
// a whole round brings down: the recovery the round ends with
// (execution.PlanGapRecoveryMutation) clears every scope over the Level.
func markerHandedOver(request execution.EvaluationRequest, due execution.DuePlan, whole bool) (map[uint32]bool, error) {
	if !whole {
		return nil, nil
	}
	recovery, err := execution.PlanGapRecoveryMutation(request.Header.Contract, due, request.Gaps)
	if err != nil || recovery == nil {
		return nil, err
	}
	cleared := make(map[execution.GapScope]bool, len(recovery.Scopes))
	for _, scope := range recovery.Scopes {
		cleared[scope.Scope] = scope.Kind == execution.GapClear
	}
	gap, _ := request.Gaps.Find(due.GapIdentity())
	handed := make(map[uint32]bool)
	for _, level := range due.CompiledPlan.Levels().All() {
		id := level.Definition().LevelID
		covered, all := false, true
		for _, scope := range gap.Scopes {
			if !scope.Scope.HasLevel || scope.Scope.LevelID == id {
				covered, all = true, all && cleared[scope.Scope]
			}
		}
		handed[id] = covered && all
	}
	return handed, nil
}

type recordResult struct {
	outcomes []execution.LevelOutcome
	state    *execution.StateEvaluation
	// gate is what became of a RECOVERY record's envelope; zero for every
	// other record.
	gate     trigger.RecoveryGateV2
	coverage execution.HistoryCoverage
	// noDataEnds is the record's updates to the no-data end index.
	noDataEnds []execution.NoDataEndUpdate
}

// normalWithheld is withheldCode on a NORMAL outcome and None on any other.
func normalWithheld(kind execution.LevelOutcomeKind, outcome trigger.LevelOutcomeV2, alertOpen func() bool) execution.RecoveryWithheldCode {
	if kind != execution.LevelOutcomeNormal {
		return execution.RecoveryWithheldNone
	}
	code := withheldCode(outcome)
	if code == execution.RecoveryWithheldNone || !alertOpen() {
		// Counted only where a zero holds an alert open: a quiet series that
		// never triggered meets its windows on every zero too, and counting
		// it would make the count the population of quiet series.
		return execution.RecoveryWithheldNone
	}
	return code
}

// seriesAlertOpen answers, once and only when asked, whether the consumer
// holds an open alert on this record's series: the alert's fingerprint from
// the Plan's output identity, asked of the open set (judged, where the set
// can say so). False without an identity or a set: nothing then holds an
// alert open that this process could know of.
func seriesAlertOpen(request execution.EvaluationRequest, due execution.DuePlan, record execution.RecordView) func() bool {
	asked, open := false, false
	return func() bool {
		if asked {
			return open
		}
		asked = true
		plan := due.CompiledPlan
		identity, ref := plan.OutputIdentity(), plan.StrategyRef()
		if identity == nil || ref.SnapshotRevision <= 0 || request.OpenAlerts == nil {
			return false
		}
		fingerprint, err := contract.MonitorDedupeMD5(ref.StrategyID, due.Identity.BusinessID,
			alertDimensions(record.Dimensions(), request.HostOverlay), *identity)
		if err != nil {
			return false
		}
		if judge, ok := request.OpenAlerts.(execution.OpenAlertJudge); ok {
			held, judged := judge.Holds(due.Identity.TenantID, ref.StrategyID, fingerprint)
			open = held || !judged && request.OpenAlerts.Contains(due.Identity.TenantID, ref.StrategyID, fingerprint)
			return open
		}
		open = request.OpenAlerts.Contains(due.Identity.TenantID, ref.StrategyID, fingerprint)
		return open
	}
}

// withheldCode is why a Level met its recovery windows and stayed NORMAL
// (contract.RecoveryWithheldReasons), as its outcome carries it; None for a
// Level nothing withheld.
func withheldCode(outcome trigger.LevelOutcomeV2) execution.RecoveryWithheldCode {
	if outcome.DecisionWindow == nil {
		return execution.RecoveryWithheldNone
	}
	return execution.RecoveryWithheldCodeOf(outcome.DecisionWindow.Recovery.Withheld)
}

// countRecoveryGate adds one RECOVERY record to the Plan's counts under the
// state of the other Level it was decided beside; a record decided beside
// none, and every other record, adds nothing.
func countRecoveryGate(counts *execution.RecoveryGateCounts, gate trigger.RecoveryGateV2) {
	switch gate.Beside {
	case trigger.RecoveryBesideLevelUnavailable:
		counts.BesideLevelUnavailable++
	case trigger.RecoveryBesideLevelRecovering:
		counts.BesideLevelRecovering++
	case trigger.RecoveryBesideLevelWithoutRecovery:
		counts.BesideLevelWithoutRecovery++
	}
}

// countOpenAlertGate adds one record's second-gate outcome to the Plan's
// counts. The outcome is empty for every record the gate was not asked
// about, which is every record that is not RECOVERY.
func countOpenAlertGate(counts *execution.OpenAlertGateCounts, gate trigger.RecoveryGateV2) {
	switch gate.OpenAlertGate {
	case trigger.OpenAlertGatePassed:
		counts.Passed++
	case trigger.OpenAlertGatePassedOneTimeClose:
		counts.PassedOneTimeClose++
	case trigger.OpenAlertGateHeldNoOpenAlert:
		counts.HeldNoOpenAlert++
	case trigger.OpenAlertGateHeldFingerprintUnknown:
		counts.HeldFingerprintUnknown++
	case trigger.OpenAlertGateHeldLevelNotOpen:
		counts.HeldLevelNotOpen++
	case trigger.OpenAlertGateNotConfigured:
		counts.NotConfigured++
	case trigger.OpenAlertGateProtocolNotGated:
		counts.ProtocolNotGated++
	}
}

type recordDetector func() ([]detect.LevelFact, []detect.ProjectedValue, error)

// guardWindow, when not nil, is the window guardConvergenceAllowed built from
// this same view: the Plan's Level requirements with view.History applied.
// The record takes it instead of building the same window a second time, and
// applies its own point to it, so it must be this view's and used once.
func (e *Evaluator) evaluateRecordWith(ctx context.Context, request execution.EvaluationRequest, due execution.DuePlan, record execution.RecordView, view execution.RuntimeStateView, guardConvergence map[uint32]bool, guardWindow *state.Window, sample *observability.SeriesSampleReservation, partial bool, handedOver map[uint32]bool, run recordDetector) (recordResult, error) {
	series := execution.SeriesIdentityDigest(record.DimensionIdentityDigest())
	identity := execution.StateKeyIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, SeriesIdentityDigest: series}
	if view.Identity != identity {
		return recordResult{}, errors.New("alarmd evaluation: runtime state identity mismatch")
	}
	if view.Status == execution.StateRetryableIO || view.Status == execution.StateDeterministicInvalid {
		return e.constrainedRecord(request, due, record, view)
	}
	levels := due.CompiledPlan.Levels()
	window := guardWindow
	if window == nil {
		reqs, err := planLevelRequirements(due.CompiledPlan)
		if err != nil {
			return recordResult{}, err
		}
		if window, err = state.NewWindow(reqs); err != nil {
			return recordResult{}, err
		}
		if len(view.History) > 0 {
			if _, err = window.Apply(toStatePoints(view.History)); err != nil {
				return recordResult{}, err
			}
		}
	}
	facts, projected, err := run()
	if err != nil {
		return recordResult{}, err
	}
	captureSampleFacts(sample, facts, projected)
	point := state.StatePoint{RecordID: record.RecordID(), SourceTime: record.SourceTime(), Levels: make([]state.PointLevelFact, len(facts))}
	for i, f := range facts {
		point.Levels[i] = state.PointLevelFact{LevelID: f.Definition.LevelID, DetectFingerprint: f.DetectFingerprint, Result: stateFact(f.Result)}
	}
	if _, err = window.Apply([]state.StatePoint{point}); err != nil {
		return recordResult{}, err
	}
	histories := make([]trigger.LevelHistory, levels.Len())
	historyCompleteness := make(map[uint32]execution.HistoryCompleteness, levels.Len())
	// durableGuardReasons holds, per Level, the reason of the guard that is
	// active in durable state before this record: the loaded Level's WARMING or
	// GAPPED reason, superseded by a loaded Plan or Level gap marker. It is the
	// same set the result contract reads as the active guard, so it also keeps
	// a WARMING Level whose loaded history already allows convergence: a record
	// that does not converge it leaves that guard in place, and every UNKNOWN
	// outcome under it must preserve its reason.
	durableGuardReasons := make(map[uint32]execution.ReasonCode, levels.Len())
	// durableGuardOrigins is where each of those reasons came from, read from
	// the same record that supplied the reason: the Level's state, or the gap
	// marker scope that superseded it. Absent for a guard stamped without one.
	durableGuardOrigins := make(map[uint32]execution.ReasonOrigin, levels.Len())
	effective := make([]trigger.LevelEffectiveTimeFact, levels.Len())
	// Observation only. Summarize is the one place that knows both how much of
	// the window arrived and how much was asked for, and until now it kept both
	// and published neither -- which is why a permanently short window and a
	// window two rounds from converging were indistinguishable everywhere
	// downstream.
	var coverage execution.HistoryCoverage
	// Whether this round found any persisted history for this series, decided
	// once for the record rather than per Level because it is a property of the
	// state key and every Level of one record shares it.
	//
	// It is the only thing in reach that can tell a series whose identity churns
	// from a series whose data is missing. Both hold short windows for ever and
	// report the same completeness every round; the first is new each time it
	// appears and the second is not. Reading it here costs nothing -- the load
	// already happened, and its outcome is on the view being evaluated.
	fresh := view.Status == execution.StateMissingWarming
	// Which Levels could not use this record, by Level, so the window count
	// beside each one can say so. The facts are in hand here and nowhere
	// downstream.
	unusable := make(map[uint32]string, len(facts))
	for _, f := range facts {
		if f.Result == detect.FactResultUnavailable || f.Result == detect.FactResultError {
			unusable[f.Definition.LevelID] = f.ReasonCode
		}
	}
	for i, l := range levels.All() {
		h, _ := window.History(l.Definition().LevelID)
		completeness := ""
		if current, found := levelState(view, l.Definition().LevelID); found {
			guarded := current.HistoryCompleteness == execution.HistoryGapped || current.HistoryCompleteness == execution.HistoryWarming
			// A guard whose Level was last written longer ago than its window
			// spans (execution.LevelGuardLapsed) carries its reason no
			// longer: the round says its own. Its completeness holds all the
			// same, until the history converges below.
			if guarded && current.GapReasonCode != "" && !execution.LevelGuardLapsed(due, current, record.SourceTime()) {
				durableGuardReasons[l.Definition().LevelID] = current.GapReasonCode
				durableGuardOrigins[l.Definition().LevelID] = current.ReasonOrigin()
			}
			// A WARMING or GAPPED Level keeps forcing its completeness onto the
			// trigger until the loaded history already forms the required full
			// window at the last processed record; from then on the live window
			// decides, so the guard converges on the first FULL record. Before
			// this also covered GAPPED, a Plan whose gap episode was cleared
			// after RequiredFullSlots == 1 data Slot stayed GAPPED for ever.
			if guarded && !guardConvergence[l.Definition().LevelID] {
				completeness = string(current.HistoryCompleteness)
			}
		}
		readGapOpen := false
		if guarded, reason, origin, found := gapCompleteness(request.Gaps, due, l.Definition().LevelID); found {
			completeness = guarded
			durableGuardReasons[l.Definition().LevelID] = reason
			durableGuardOrigins[l.Definition().LevelID] = origin
			readGapOpen = true
		}
		held := historyView{HistoryView: h, completeness: completeness, undecided: undecidedTimes(l, view.History, record, facts)}
		lastReal := int64(0)
		if stored, found := levelState(view, l.Definition().LevelID); found {
			lastReal = stored.LastRealPointTime
		}
		histories[i] = trigger.LevelHistory{LevelID: l.Definition().LevelID, View: held, ReadGapOpen: readGapOpen, LastRealPoint: lastReal}
		// One walk for the counts and the holes: the summary visits every
		// position and classifies it, and a second walk over a day-long
		// window would double the dearest read on this path for exactly the
		// windows most likely to be short.
		summary, holes := held.summarizeHoles(ctx, record.SourceTime(), l.RequiredDetectHistoryPoints(), execution.MaxWindowHolesListed)
		historyCompleteness[l.Definition().LevelID] = execution.HistoryCompleteness(summary.Completeness)
		// completeness is non-empty exactly when a guard is forcing this Level's
		// verdict, so the same variable that decides what gets reported also says
		// whether it was decided now. It is the only place that knows: by the
		// time the summary is returned the forced value and the computed one are
		// the same field.
		coverage.Observe(summary.ValidPositions, summary.RequiredPositions, completeness != "", fresh)
		coverage.ObserveWindowStart(summary.WindowStart)
		if record.SourceTime() > coverage.End {
			coverage.End = record.SourceTime()
		}
		if reason, unusableHere := unusable[l.Definition().LevelID]; unusableHere {
			coverage.ObserveUnusable(reason)
		}
		// The short window by name: which series, and which of its positions
		// are empty -- from the walk above, so the named holes and the
		// shortfall are one count.
		if summary.ValidPositions < summary.RequiredPositions {
			// The guard's reason belongs to a window whose verdict the guard
			// held. A Level loaded WARMING or GAPPED keeps its reason in
			// durableGuardReasons after its guard converges, and from that
			// round the live window decides -- so the reason passed
			// unconditionally described a verdict no guard held, and the
			// reader refused the whole run's coverage under
			// WINDOW_GUARD_REASON_UNGUARDED for it. It fired twenty to thirty
			// times per ten minutes on a running deployment: that many runs
			// reported no coverage at all, on the converging round of a Level
			// whose live window was still short.
			guardReason := execution.ReasonCode("")
			if completeness != "" {
				guardReason = durableGuardReasons[l.Definition().LevelID]
			}
			coverage.ObserveWindow(execution.WindowCoverage{
				Plan: due.Identity, LevelID: l.Definition().LevelID, Series: series,
				Valid: summary.ValidPositions, Required: summary.RequiredPositions, End: record.SourceTime(),
				Missing: holes.Missing, MissingTotal: holes.MissingTotal,
				Unusable: holes.Unusable, UnusableTotal: holes.UnusableTotal,
				Guarded: completeness != "", GuardReason: guardReason, Fresh: fresh,
			})
		}
		fact, found := effectiveFact(request.Header, due.Identity, l.Definition().LevelID, series)
		if !found {
			return recordResult{}, errors.New("alarmd evaluation: EffectiveTime fact missing")
		}
		effective[i] = trigger.LevelEffectiveTimeFact{LevelID: l.Definition().LevelID, Fact: fact}
		if sampled := sample.Level(l.Definition().LevelID); sampled != nil {
			sampled.HistoryCompleteness = summary.Completeness
			sampled.HistoryValid, sampled.HistoryRequired = summary.ValidPositions, summary.RequiredPositions
			sampled.HistoryStart, sampled.HistoryEnd = summary.WindowStart, summary.WindowEnd
			sampled.HistoryForced, sampled.Fresh = completeness != "", fresh
			sampled.EffectiveStatus = string(fact.Status())
		}
	}
	tfacts := make([]trigger.DetectionFact, len(facts))
	for i, f := range facts {
		var projection, algorithm, group *uint32
		if f.Evidence.HasProjectedValue {
			value := f.Evidence.ProjectedValueOrdinal
			projection = &value
		}
		if f.Evidence.HasMatchedAlgorithm {
			value := f.Evidence.MatchedAlgorithmOrdinal
			algorithm = &value
		}
		if f.Evidence.HasMatchedGroup {
			value := f.Evidence.MatchedGroupOrdinal
			group = &value
		}
		var inputs []trigger.DetectionInputEvidence
		for _, input := range f.Evidence.Inputs {
			inputs = append(inputs, trigger.DetectionInputEvidence{ProjectedValueOrdinal: input.ProjectedValueOrdinal, Decided: input.Decided, Matched: input.Matched})
		}
		tfacts[i] = trigger.DetectionFact{Definition: f.Definition, DetectFingerprint: f.DetectFingerprint, Result: f.Result, ReasonCode: f.ReasonCode, Evidence: trigger.DetectionEvidence{PredicateDigest: f.Evidence.PredicateDigest, ProjectedValueOrdinal: projection, MatchedAlgorithmOrdinal: algorithm, MatchedGroupOrdinal: group, ResultReason: f.Evidence.ResultReason, Inputs: inputs}}
	}
	tvalues := make([]trigger.ProjectedValue, len(projected))
	for i, v := range projected {
		tvalues[i] = trigger.ProjectedValue{CanonicalDecimal: v.CanonicalDecimal, Available: v.Available, ReasonCode: v.ReasonCode}
	}
	// The request's named inputs, which the held recovery, the effective
	// time's check and the freeze below all judge a Level by: concatenated
	// at most once for the record, and not at all for a record none of them
	// asks about - every Level in its hours and decided, the common round.
	var bindings []execution.NamedInputBinding
	bindingsRead := false
	inputs := func() []execution.NamedInputBinding {
		if !bindingsRead {
			bindings, bindingsRead = evaluationBindings(request), true
		}
		return bindings
	}
	// A recovery reached on a round whose own inputs were incomplete is held,
	// and carries the reason of the guard this round proposes.
	//
	// decision-022 relaxed one gate and only one: an incomplete *history*
	// no longer stands in the way of closing what is open, because the
	// recovery walk now reads the positions it actually observed. The
	// completeness of *this round's inputs* is a different question with
	// the same shape, and the trigger cannot see it - it is handed facts,
	// not the bindings they were detected from. The newest position the
	// walk counts is this record's own fact, so a fact detected on a
	// dependency that came back empty would be counted as observed
	// evidence when it is exactly the thing that was not observed.
	//
	// Held inside the trigger, not folded on its result: the record's
	// result, the recovery gate and the envelope are derived from the
	// Levels' verdicts there, and a RECOVERY rewritten after the envelope
	// was built left the envelope saying RECOVERY beside an UNKNOWN
	// outcome, which the result contract refuses for the whole Slot.
	//
	// ABNORMAL is deliberately not held: a degraded input may still have
	// crossed a threshold, and refusing to say so is the one direction of
	// this rule that loses an alert.
	holdRecovery := func(levelID uint32) (string, bool) {
		folded, proposed := execution.RoundGuardReasonForLevel(inputs(), due.Identity, levelID)
		return string(folded), proposed
	}
	notJudgedFrom, notJudgedThrough := notJudgedAbsent(request.Inputs, due, record)
	tr, err := trigger.EvaluateV2(trigger.EvaluationRequestV2{TenantID: due.Identity.TenantID, BusinessID: due.Identity.BusinessID, Plan: due.CompiledPlan, Record: trigger.DetectionRecord{RecordID: record.RecordID(), SourceTime: record.SourceTime(), ProjectedValues: tvalues, LevelFacts: tfacts}, RecordRef: contract.TriggerRecordRefV1{RecordID: record.RecordID(), SourceTime: record.SourceTime(), DimensionIdentityDigest: string(series), Dimensions: alertDimensions(record.Dimensions(), request.HostOverlay)}, Observed: contract.TriggerObservedV1{Values: observedValues(due.CompiledPlan, inputs(), record)}, Histories: histories, EffectiveTimeFacts: effective, EvaluationTime: int64(request.Header.Contract.Slot.EvaluationTime), DecisionTime: request.Header.DecisionTime, ReadHoldMillis: request.Header.Contract.ReadHoldMillis, ReadEnd: primaryReadEnd(request.Header, due.Identity), SeriesSeenBefore: !fresh, ExecutionID: request.Header.ExecutionID, Limits: e.limits.Trigger, OpenAlerts: request.OpenAlerts, HoldRecovery: holdRecovery, NamedOutputs: request.NamedOutputs,
		NotJudgedFrom: notJudgedFrom, NotJudgedThrough: notJudgedThrough,
		ZeroCountIsNoObservation: zeroCountIsNoObservation(request.Header.Requirements, due.Identity),
		NoDataEndSource:          e.noDataEndSource(request.Header, due.Identity, series, record.SourceTime())})
	if err != nil {
		return recordResult{}, err
	}
	outcomes := make([]execution.LevelOutcome, len(tr.LevelOutcomes))
	// A FULL query may legitimately contain no historical point for this
	// series. Detection then freezes business evaluation, but its UNKNOWN
	// outcome still needs an exact durable Level guard. Existing guards keep
	// their original reason; schedule suppression alone never creates a gap.
	missingInputGuards := make(map[uint32]execution.ReasonCode)
	for _, outcome := range tr.LevelOutcomes {
		if outcome.UnavailableReason == "" {
			continue
		}
		// A Level of an item detected over several inputs is written below,
		// once its outcome's reason is known.
		if _, guarded := durableGuardReasons[outcome.LevelID]; guarded || strictLevel(due.CompiledPlan, outcome.LevelID) {
			continue
		}
		for _, fact := range facts {
			if fact.Definition.LevelID == outcome.LevelID && fact.Result == detect.FactResultUnavailable && fact.ReasonCode == outcome.UnavailableReason {
				missingInputGuards[outcome.LevelID] = execution.ReasonCode(fact.ReasonCode)
				break
			}
		}
	}
	// A provable PARTIAL round writes every Level GAPPED for its input, with
	// the fact the round decided (016 B3b): an ABNORMAL Level its anomalous
	// point - the history counts it - and the others their point unavailable
	// (partialRoundFacts).
	// partial is the series' own gate's (provablePartialRound): the PARTIAL
	// PRIMARY let through only provable, and under a guard its proofs stand
	// on - one decision for the series' every record.
	if partial {
		for _, outcome := range tr.LevelOutcomes {
			if _, guarded := missingInputGuards[outcome.LevelID]; !guarded {
				missingInputGuards[outcome.LevelID] = execution.ReasonCode(contract.ReasonQueryPartial)
			}
		}
	}
	alertOpen := seriesAlertOpen(request, due, record)
	for i, o := range tr.LevelOutcomes {
		kind := execution.LevelOutcomeKind(o.Result)
		reason := execution.ReasonCode(observability.ReasonNone)
		// guardTail: the UNKNOWN below carries a standing guard's reason
		// because of that guard alone, this round adding nothing of its own
		// (unknownOnlyForItsHistory).
		guardTail := false
		// carried: the reason is the stored guard's, not anything this
		// round's inputs said; origin is where that guard came from.
		carried, origin := false, execution.ReasonOrigin{}
		if kind == "" {
			kind = execution.LevelOutcomeUnknown
			reason = execution.ReasonCode(o.UnavailableReason)
			if reason == "" {
				reason = execution.ReasonCode(o.SuppressedReason)
			}
			// The result contract requires an UNKNOWN outcome under an active
			// guard to carry that guard's reason, whether the trigger or a
			// missing dependency point made it UNKNOWN. Only a record that
			// converges the guard keeps its own local reason.
			//
			// And a Level its effective time suppressed: it was not evaluated
			// because it was outside its hours, and that is what its outcome
			// says, guard or no guard, as long as its inputs were whole - the
			// contract's own predicate, so the two read one round alike. Its
			// history still advances and keeps its completeness, and the guard
			// its reason, on the Level's state. Taking the guard's reason here
			// made every out-of-hours round of a gapped history read as a gap,
			// and a window of nothing but such rounds read as data that did
			// not arrive.
			suppressed := o.UnavailableReason == "" && o.SuppressedReason == contract.ReasonEffectiveTimeInactive &&
				execution.InputAllowsStateAdvance(inputs(), execution.LevelOutcome{
					Plan: due.Identity, LevelID: o.LevelID, SeriesIdentityDigest: series,
					Record: execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()}, Outcome: kind})
			if guarded, found := durableGuardReasons[o.LevelID]; found && !suppressed && guardStaysActive(o, historyCompleteness[o.LevelID]) {
				reason, guardTail = guarded, unknownOnlyForItsHistory(o)
				carried, origin = true, durableGuardOrigins[o.LevelID]
				// Unless this round has incomplete inputs of its own for the
				// Level. Then the guard that ends up covering this outcome is
				// the one this round proposes, carrying the fold of those
				// inputs -- so that is the reason the outcome has to carry,
				// and taking the stored marker's instead is what made the two
				// disagree on every Slot of an already guarded Level.
				//
				// Same function, same inputs, called from the two places the
				// contract compares. The stored reason stays for a round that
				// adds nothing: it is still the reason the guard is up.
				if folded, proposed := execution.RoundGuardReasonForLevel(
					inputs(), due.Identity, o.LevelID,
				); proposed {
					reason, guardTail = folded, false
					carried, origin = false, execution.ReasonOrigin{}
				}
			}
			// A Level of an item detected over several inputs: its detection
			// names an undecided round by the first input it met unread, in
			// algorithm order - a point the PRIMARY lacks beside an input that
			// came back PARTIAL, say - and the guard this round proposes for
			// it folds the reasons of its incomplete inputs, which the result
			// contract compares with the outcome's: a Plan that could not
			// finish its round for as long as that lasted. The fold, when the
			// round proposes one, guarded or not. MULTI_DETECT_INPUT_MISSING -
			// a point missing from inputs that all completed - is no input's
			// reason and is in no fold: it stays only where nothing is.
			if !carried && o.UnavailableReason != "" && strictLevel(due.CompiledPlan, o.LevelID) {
				if folded, proposed := execution.RoundGuardReasonForLevel(inputs(), due.Identity, o.LevelID); proposed {
					reason = folded
				}
			}
		}
		outcomes[i] = execution.LevelOutcome{Plan: due.Identity, LevelID: o.LevelID, SeriesIdentityDigest: series, Record: execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()}, Outcome: kind, ReasonCode: reason,
			// The result contract expects one envelope per record with a
			// business outcome. A record the recovery gate held has RECOVERY
			// outcomes and no envelope, and says so on each of them.
			EnvelopeHeld: tr.RecoveryGate.Held && kind == execution.LevelOutcomeRecovery,
			// A RECOVERY the envelope left out because the alert is at
			// another Level: the Level still recovers in the state, and the
			// contract does not look for it in the event. No reason: a
			// successful RECOVERY carries none, and its readers read the
			// outcome.
			EventOmitted: kind == execution.LevelOutcomeRecovery && slices.Contains(tr.OmittedRecoveryLevels, o.LevelID),
			GuardTail:    guardTail, ReasonCarried: carried,
			RecoveryWithheld: normalWithheld(kind, o, alertOpen)}.WithReasonOrigin(origin)
	}
	if partial {
		partialRoundOutcomes(due, inputs(), outcomes)
	}
	// A Level of an item detected over several inputs writes every round it
	// could not decide as a point it could not use, under a standing guard
	// too, where any other Level writes only the round that raises its guard
	// and freezes after: its recovery walk reads that point as neither quiet
	// nor anomalous, while a round left unwritten is a hole, and a hole a
	// read has covered is a quiet minute - an input missing for as many
	// rounds as the recovery asks for would have closed the alert on them.
	// The guard is written with the reason the round's outcome carries: the
	// fold of its incomplete inputs, the standing guard's, or the missing
	// point's.
	// The round is undecided for the series once, whatever its levels: the
	// levels share their inputs, and an input with nothing to judge at the
	// round - not read, or read without the series - leaves every level
	// undecided alike.
	undecidedObserved := false
	for i, outcome := range tr.LevelOutcomes {
		if outcome.UnavailableReason == "" || outcomes[i].Outcome != execution.LevelOutcomeUnknown ||
			!strictLevel(due.CompiledPlan, outcome.LevelID) {
			continue
		}
		for _, fact := range facts {
			if fact.Definition.LevelID == outcome.LevelID && fact.Result == detect.FactResultUnavailable && fact.ReasonCode == outcome.UnavailableReason {
				missingInputGuards[outcome.LevelID] = outcomes[i].ReasonCode
				if e.observeUndecided != nil && !undecidedObserved {
					e.observeUndecided(undecidedReason(inputs(), due.Identity, outcome.LevelID))
					undecidedObserved = true
				}
				break
			}
		}
	}
	// A guard the Plan's gap marker holds and this round brings down
	// (markerHandedOver) goes to the Level's State with the reason the
	// Level's UNKNOWN carries: a Level that advances writes it there under
	// the guard (buildMutation), and one that froze for its own history - a
	// ring ratio whose previous point is 0 - writes it here. Nothing else
	// would hold that reason once the marker is gone.
	for i, outcome := range tr.LevelOutcomes {
		// Such a Level froze (StateFreeze, always for a reason it could not
		// judge: an UNKNOWN), its round whole and proposing nothing: its
		// outcome carries the guard's reason (guardStaysActive).
		if _, written := missingInputGuards[outcome.LevelID]; !written && handedOver[outcome.LevelID] &&
			outcome.StateDisposition != trigger.StateAdvance {
			missingInputGuards[outcome.LevelID] = outcomes[i].ReasonCode
		}
	}
	// A Level the trigger would advance while its outcome is UNKNOWN records
	// a business fact into a history the guard has not yet released. The
	// result contract admits that only when every input of the Level was
	// complete: a fact detected on a missing or partial dependency must not
	// become the history a warm-up completes on. The trigger sees facts, not
	// inputs, so the Level is held back here, by the contract's own
	// predicate, and stays frozen for this record: no fact, no advance, its
	// guard as it was.
	for i, outcome := range tr.LevelOutcomes {
		if outcome.StateDisposition != trigger.StateAdvance || outcomes[i].Outcome != execution.LevelOutcomeUnknown {
			continue
		}
		if !execution.InputAllowsStateAdvance(inputs(), outcomes[i]) {
			tr.LevelOutcomes[i].StateDisposition = trigger.StateFreeze
			// A frozen Level does not warm its guard, so it is not the
			// guard's tail whatever made it UNKNOWN (unknownOnlyForItsHistory).
			outcomes[i].GuardTail = false
		}
	}
	advance := false
	for _, outcome := range tr.LevelOutcomes {
		if outcome.StateDisposition == trigger.StateAdvance {
			advance = true
		}
		// The verdict and the window it was reached on, side by side. The
		// trigger does not carry completeness on an ABNORMAL outcome -- it
		// decides that result before it reads the summary -- so it is taken
		// from the map this function filled when it summarised the Level.
		if outcome.Result == contract.LevelResultAbnormal {
			coverage.Abnormal++
			if historyCompleteness[outcome.LevelID] != execution.HistoryFull {
				coverage.AbnormalOnIncomplete++
			}
		}
		// The recovery windows undecided rounds held, beside the verdicts.
		if held := outcome.UndecidedHeld; e.observeRecoveryHeld != nil && (held.End > 0 || held.Inside > 0) {
			e.observeRecoveryHeld(held.End, held.Inside)
		}
	}
	e.attributeBusiness(tr.TriggerEvent, due.CompiledPlan)
	if tr.Snapshot != nil && e.observeSnapshot != nil {
		e.observeSnapshot(tr.Snapshot.States, tr.Snapshot.Result)
	}
	events, withoutMessage := keptEvents(tr, execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()})
	result := recordResult{outcomes: outcomes, gate: tr.RecoveryGate, coverage: coverage,
		noDataEnds: e.noDataEndUpdates(request, due, record, view, tr.LevelOutcomes)}
	if partial {
		var holes uint32
		facts, holes = partialRoundFacts(facts, outcomes)
		if holes > 0 && e.observePartialUnavailable != nil {
			e.observePartialUnavailable(holes)
		}
	}
	if advance || len(missingInputGuards) > 0 {
		mutation, err := buildMutation(request, due, record, view, facts, tr.LevelOutcomes, historyCompleteness,
			durableGuards{reasons: durableGuardReasons, origins: durableGuardOrigins}, missingInputGuards)
		if err != nil {
			return recordResult{}, err
		}
		result.state = &execution.StateEvaluation{Mutation: mutation, Events: events, WithoutMessage: withoutMessage,
			Class: seriesClassOf(tr.LevelOutcomes)}
	}
	captureSampleDecision(sample, tr)
	return result, nil
}

// keptEvents is what the series keeps of the event its record decided: the
// event, or - when its protocol has no message for it, so the trigger did not
// build it - its identity only: the record, the kind and the format. The
// identity is what the result contract and the output line count it by, as
// they did when the envelope was built and dropped here.
func keptEvents(tr trigger.EvaluationResultV2, record execution.RecordAnchor) ([]contract.TriggerEventV1, []execution.EventWithoutMessage) {
	switch {
	case tr.WithoutMessageFormat != "":
		return nil, []execution.EventWithoutMessage{{Record: record, EventKind: tr.RecordResult, Format: tr.WithoutMessageFormat}}
	case tr.TriggerEvent == nil:
		return nil, nil
	default:
		return []contract.TriggerEventV1{*tr.TriggerEvent}, nil
	}
}

// seriesClassOf is what one record decided, as its Levels decided it: the
// highest class among them (execution.HigherSeriesClass), so the record is
// stable_normal only when every Level is. Read off this round's results and
// windows, never off the Level metadata the stored record keeps.
func seriesClassOf(outcomes []trigger.LevelOutcomeV2) execution.SeriesClass {
	var class execution.SeriesClass
	for _, outcome := range outcomes {
		class = execution.HigherSeriesClass(class, levelClassOf(outcome))
	}
	return class
}

// levelClassOf is one Level's class (execution.SeriesClass), from the windows
// it decided on. A RECOVERY is classed as a NORMAL is: the recovery walk finds
// its misses on every quiet series, round after round, so the decision alone
// does not tell a series that just recovered from one that never triggered,
// and the round that ends an alert is not told apart from the rounds after it
// - the window that met the trigger has its oldest position past the Level's
// retention by then. What is told apart exactly is the line a steady series
// is drawn by: stable_normal holds no anomaly in any position the trigger or
// the recovery walk read; any anomaly there is counting_trigger, an alert
// still open by its own windows counting_recovery. A NORMAL whose recovery the
// walk found due but withheld (a zero that is no observation, a source not
// known alive) with anomalies still in reach has its alert open.
func levelClassOf(outcome trigger.LevelOutcomeV2) execution.SeriesClass {
	window := outcome.DecisionWindow
	switch outcome.Result {
	case contract.LevelResultAbnormal:
		return execution.SeriesClassTransition
	case contract.LevelResultRecovery, contract.LevelResultNormal:
		withheld := window != nil && window.Recovery.Withheld != ""
		switch {
		case outcome.RecoveryOpen || withheld && outcome.SpanAnomalous:
			return execution.SeriesClassCountingRecovery
		case window != nil && window.Trigger.ObservedAnomalies > 0 || outcome.SpanAnomalous:
			return execution.SeriesClassCountingTrigger
		}
		// A RECOVERY is decided before the completeness gate (decision-022),
		// on a gapped or warming history too: quiet in what it read, it is
		// still a history with holes, not a steady series.
		switch outcome.HistoryCompleteness {
		case trigger.HistoryGapped:
			return execution.SeriesClassGapped
		case trigger.HistoryWarming:
			return execution.SeriesClassWarming
		}
		return execution.SeriesClassStableNormal
	case "":
		switch outcome.HistoryCompleteness {
		case trigger.HistoryGapped:
			return execution.SeriesClassGapped
		case trigger.HistoryWarming:
			return execution.SeriesClassWarming
		}
	}
	return execution.SeriesClassOther
}

// appendKept adds one record's kept outputs to the series': its events and
// the identities of the events it did not keep. One step for both, because
// the series' mutation carries the two together and a record whose events
// were folded in while its identities were not would lose them from every
// count the write adds back.
func appendKept(events []contract.TriggerEventV1, withoutMessage []execution.EventWithoutMessage, state *execution.StateEvaluation) ([]contract.TriggerEventV1, []execution.EventWithoutMessage) {
	return append(events, state.Events...), append(withoutMessage, state.WithoutMessage...)
}

// evaluateSeriesWith evaluates one due Plan and one series. The slice
// contains one named-input request per compiled Level and must exactly cover
// the Plan. hostOverlay, when the series has one, is what its alert identity
// reads over its own dimensions (EvaluationRequest.HostOverlay); namedOutputs,
// when the Plan records named outputs, is where they are recorded
// (EvaluationRequest.NamedOutputs).
func (e *Evaluator) evaluateSeriesWith(
	ctx context.Context,
	header execution.InternalExecutionHeader,
	inputs []execution.SeriesEvaluationInputRequest,
	stateResult execution.StatePreflightResult,
	gaps execution.GapLoadResult,
	openAlerts contract.OpenAlertSet,
	hostOverlay map[string]json.RawMessage,
	namedOutputs *execution.NamedOutputRecords,
	absenceHeld map[string]struct{},
) (execution.PlanEvaluationResult, error) {
	if e == nil || len(inputs) == 0 {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named inputs are required")
	}
	first := inputs[0]
	if first.Contract != header.Contract || first.Consumer.Plan.Validate() != nil || first.SeriesIdentity == "" {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named input identity differs from frozen header")
	}
	var due execution.DuePlan
	foundPlan := false
	for _, candidate := range header.DuePlans {
		if candidate.Identity == first.Consumer.Plan {
			due, foundPlan = candidate, true
			break
		}
	}
	if !foundPlan || due.CompiledPlan == nil {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named input Plan is missing")
	}
	// Everything below asks the Plan which levels it has, and from here on the
	// Plan is the one this kind of series is judged against. A real series sees
	// the strategy's declared levels; a synthetic no-data series sees the
	// no-data level and nothing else.
	due, err := execution.PlanViewFor(due, first.Kind)
	if err != nil {
		return execution.PlanEvaluationResult{}, err
	}
	if uint64(due.CompiledPlan.Levels().Len()) > e.limits.MaxLevels {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named input Plan is over budget")
	}
	byLevel := make(map[uint32]execution.SeriesEvaluationInputRequest, len(inputs))
	for _, input := range inputs {
		if input.Contract != header.Contract || input.Consumer.Plan != due.Identity || !input.Consumer.HasLevel ||
			input.SeriesIdentity != first.SeriesIdentity {
			return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named inputs span Plan, contract or series")
		}
		if _, duplicate := byLevel[input.Consumer.LevelID]; duplicate {
			return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: duplicate named input Level")
		}
		byLevel[input.Consumer.LevelID] = input
	}
	levels := due.CompiledPlan.Levels()
	if len(byLevel) != levels.Len() {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named inputs do not exactly cover compiled Levels")
	}
	ordered := make([]execution.SeriesEvaluationInputRequest, levels.Len())
	for index, level := range levels.All() {
		if inputs[index].Consumer.LevelID != level.Definition().LevelID {
			return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named inputs are not in compiled Level order")
		}
		input, ok := byLevel[level.Definition().LevelID]
		if !ok {
			return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named inputs do not exactly cover compiled Levels")
		}
		ordered[index] = input
	}
	// A series whose PRIMARY came back PARTIAL, provably (016 B3b): read and
	// judged, its Levels proving what they can (partialRoundOutcomes).
	partial := provablePartialRound(due, ordered, gaps)
	primaryRecords, err := commonPrimaryRecordsOf(ordered, partial)
	if err != nil {
		return execution.PlanEvaluationResult{}, err
	}
	if len(primaryRecords) == 0 {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: named-input series has no PRIMARY record")
	}
	prepared, err := e.detect.PreparePlan(due.CompiledPlan)
	if err != nil {
		return execution.PlanEvaluationResult{}, err
	}
	identity := execution.StateKeyIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, SeriesIdentityDigest: first.SeriesIdentity}
	view, ok := stateResult.Find(identity)
	if !ok {
		return execution.PlanEvaluationResult{}, errors.New("alarmd evaluation: runtime state missing")
	}
	converged, guardWindow, err := guardConvergenceAllowed(view, due.CompiledPlan)
	if err != nil {
		return execution.PlanEvaluationResult{}, err
	}
	// The record evaluator judges a Level's inputs by the same bindings the
	// result contract will, so the series' named inputs travel with the
	// request rather than only its header.
	legacy := execution.EvaluationRequest{Header: header, Inputs: inputs, State: stateResult, Gaps: gaps, OpenAlerts: openAlerts,
		HostOverlay: hostOverlay, NamedOutputs: namedOutputs, AbsenceHeld: absenceHeld}
	result := execution.PlanEvaluationResult{Plan: due.Identity, Disposition: execution.PlanDecided, ReasonCode: observability.ReasonNone}
	// What the loads decide, before anything is evaluated. A load that failed
	// or is terminal settles the Plan's disposition on its own; the outcome
	// fold at the end only speaks when they did not.
	loaded := dispositionFromLoads(view, gaps, due)
	if loaded.decided {
		result.Disposition, result.ReasonCode = loaded.disposition, loaded.reason
	}
	// A round whose loads were whole and every input it read for the Plan
	// came back whole is a healthy Slot for the marker, whatever its series
	// write (wholeRound) - never a provable PARTIAL one, whose PRIMARY is
	// PARTIAL; the Levels whose guard it brings down hand it to their State.
	whole := !loaded.decided && wholeRound(ordered, due, gaps)
	handedOver, err := markerHandedOver(legacy, due, whole)
	if err != nil {
		return execution.PlanEvaluationResult{}, err
	}
	var final *execution.StateEvaluation
	var events []contract.TriggerEventV1
	var withoutMessage []execution.EventWithoutMessage
	var affected []execution.RecordAnchor
	var class execution.SeriesClass
	// The history as the store holds it, kept apart from the provisional view
	// the records build on each other. A Slot with several records advances the
	// view record by record, but the mutation that leaves the Slot describes one
	// write against the record that was loaded, so its base is this one and its
	// points are every point the Slot added.
	baseHistory := view.History
	var delta []execution.StateHistoryPoint
	for recordIndex, record := range primaryRecords {
		if loaded.constrains {
			// The Plan's own gap marker could not be read, or is terminal. The
			// guard state this round would be judged against is unknown, so
			// every series is held where it is and nothing is written: a State
			// advance decided without knowing the guard is the one write that
			// cannot be taken back.
			result.LevelOutcomes = append(result.LevelOutcomes,
				constrainedOutcomes(due, record, first.SeriesIdentity, loaded.outcome, loaded.reason)...)
			continue
		}
		// A sample is reserved only for a record that is going to be evaluated:
		// a constrained round above writes nothing and has nothing to sample.
		var sample *observability.SeriesSampleReservation
		if recordIndex == 0 && e.samples != nil {
			sample = e.reserveSeriesSample(ctx, header, due, ordered, record, view)
		}
		// The first record reads the loaded view, so it takes the window the
		// guard already built from it; a later record reads the provisional
		// view the records before it left, and builds its own.
		var reuse *state.Window
		if recordIndex == 0 && !e.rebuildGuardWindow {
			reuse, guardWindow = guardWindow, nil
		}
		one, runErr := e.evaluateRecordWith(ctx, legacy, due, record, view, converged, reuse, sample, partial, handedOver, func() ([]detect.LevelFact, []detect.ProjectedValue, error) {
			facts, projected, _, detectErr := e.detect.EvaluatePreparedSeriesRecord(ctx, prepared, ordered, record)
			return facts, projected, detectErr
		})
		if runErr != nil {
			sample.Cancel()
			return execution.PlanEvaluationResult{}, runErr
		}
		finishSeriesSample(sample, one)
		result.LevelOutcomes = append(result.LevelOutcomes, one.outcomes...)
		countRecoveryGate(&result.RecoveryGate, one.gate)
		result.NoDataEnds = append(result.NoDataEnds, one.noDataEnds...)
		countOpenAlertGate(&result.OpenAlertGate, one.gate)
		result.HistoryCoverage.Merge(one.coverage)
		if one.state != nil {
			for _, point := range one.state.Mutation.Points {
				if delta, err = appendHistoryPoint(delta, point); err != nil {
					return execution.PlanEvaluationResult{}, err
				}
			}
			// Only when another record of this Slot will read it. The view is
			// the merged window, and materializing one per record of a Slot
			// that has a single record puts back the per-round allocation this
			// mutation shape exists to remove.
			if recordIndex+1 < len(primaryRecords) {
				if view, err = applyProvisional(view, one.state.Mutation); err != nil {
					return execution.PlanEvaluationResult{}, err
				}
			}
			// One write for every record of the series this Slot read: it
			// takes the highest class any of them decided, so a record that
			// changed state is not hidden behind a later one that did not.
			class = execution.HigherSeriesClass(class, one.state.Class)
			final = one.state
			events, withoutMessage = appendKept(events, withoutMessage, one.state)
			affected = append(affected, execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()})
		}
	}
	if final != nil {
		mutation := final.Mutation
		mutation.AffectedRecords = affected
		mutation.BaseHistory, mutation.Points = baseHistory, delta
		mutation, err = execution.BuildStateMutation(mutation)
		if err != nil {
			return execution.PlanEvaluationResult{}, err
		}
		final.Mutation, final.Events, final.WithoutMessage = mutation, events, withoutMessage
		final.Class, final.NoData = class, first.Kind == execution.SeriesKindNoData
		result.StateResults = []execution.StateEvaluation{*final}
	}
	// A PARTIAL round is no full Slot: it warms no guard, the worker's own
	// guard statement covers it. A round that wrote no State is one all the
	// same when its loads were whole and every input it read for the Plan
	// came back whole: its Levels froze for their own histories, not for
	// what the marker guards (wholeRound).
	healthy := len(result.StateResults) > 0 || whole
	if gapMutation, gapErr := planGapRecoveryMutation(legacy, due, healthy && !partial); gapErr != nil {
		return execution.PlanEvaluationResult{}, gapErr
	} else if gapMutation != nil {
		result.GuardAfterState = []execution.PlanGapMutation{*gapMutation}
	}
	// The outcome fold, and only when the loads left the disposition alone.
	// It reads what the Levels concluded, which says nothing about whether the
	// records those conclusions came from could be read at all: a series whose
	// State load failed concludes UNKNOWN, and folding that to DECIDED_DEGRADED
	// is how a Plan that has to be retried came to be reported as decided.
	if !loaded.decided {
		for _, outcome := range result.LevelOutcomes {
			if outcome.Outcome == execution.LevelOutcomeUnknown || outcome.Outcome == execution.LevelOutcomeTerminal {
				result.Disposition, result.ReasonCode = execution.PlanDecidedDegraded, outcome.ReasonCode
				// The Plan's reason is this outcome's, and so is whether it
				// was carried from a stored guard and where that came from.
				result.ReasonCarried, result.ReasonOrigin = outcome.ReasonCarried, outcome.ReasonOrigin()
				break
			}
		}
		// A PARTIAL round is decided degraded for its input even when every
		// Level proved ABNORMAL, and so is one judged on a part.
		if (partial || answeredInPart(ordered)) && result.Disposition == execution.PlanDecided {
			result.Disposition, result.ReasonCode = execution.PlanDecidedDegraded, execution.ReasonCode(contract.ReasonQueryPartial)
		}
	}
	return result, nil
}

// loadDisposition is what a Plan's loads settle before anything is evaluated.
//
// constrains says every series of the Plan is held rather than evaluated. That
// is the gap's doing, not the State's: a gap marker that could not be read or
// is terminal leaves the guard state of the whole Plan unknown, and a Level
// whose guard is unknown must not advance. A State load that failed is one
// series' problem -- the others read their own keys and evaluate normally --
// and constrainedRecord already holds that series where it is.
type loadDisposition struct {
	decided     bool
	constrains  bool
	disposition execution.PlanDisposition
	reason      execution.ReasonCode
	outcome     execution.LevelOutcomeKind
}

// dispositionFromLoads reads the two loads this round was handed.
//
// A failed State or gap load is retry-pending: the round can be run again and
// is expected to succeed, and the contract requires that Plan to say so --
// reporting it as decided is a Plan that will not be retried and whose result
// was reached without the state it was supposed to read. A terminal gap marker
// is TERMINAL instead: retrying reads the same broken marker.
//
// The State reason comes first when both loads failed, so the Plan names the
// one closest to what it could not do. Retrying is idempotent either way; a
// stable choice is what keeps the same round reporting the same reason.
func dispositionFromLoads(
	view execution.RuntimeStateView, gaps execution.GapLoadResult, due execution.DuePlan,
) loadDisposition {
	marker, found := gaps.Find(due.GapIdentity())
	if view.Status == execution.StateRetryableIO {
		if found && marker.Status == execution.GapUnavailable {
			// Both failed. The Plan is held whole -- the gap's doing -- and
			// names the State's reason, which is the one this series met first.
			return loadDisposition{decided: true, constrains: true,
				disposition: execution.PlanRetryPending, reason: view.ReasonCode,
				outcome: execution.LevelOutcomeUnknown}
		}
		return loadDisposition{decided: true,
			disposition: execution.PlanRetryPending, reason: view.ReasonCode}
	}
	if !found {
		return loadDisposition{}
	}
	switch marker.Status {
	case execution.GapUnavailable:
		return loadDisposition{decided: true, constrains: true,
			disposition: execution.PlanRetryPending, reason: marker.ReasonCode,
			outcome: execution.LevelOutcomeUnknown}
	case execution.GapTerminal:
		// Retryable outranks terminal wherever both are in play: a round that
		// can succeed on its own should be given the chance, and a terminal
		// marker is still terminal on the next round.
		return loadDisposition{decided: true, constrains: true,
			disposition: execution.PlanTerminal, reason: marker.ReasonCode,
			outcome: execution.LevelOutcomeTerminal}
	default:
		return loadDisposition{}
	}
}

// constrainedOutcomes is one record's Levels held where they are, each naming
// the load that held them.
func constrainedOutcomes(
	due execution.DuePlan, record execution.RecordView, series execution.SeriesIdentityDigest,
	kind execution.LevelOutcomeKind, reason execution.ReasonCode,
) []execution.LevelOutcome {
	outcomes := make([]execution.LevelOutcome, 0, due.CompiledPlan.Levels().Len())
	for _, level := range due.CompiledPlan.Levels().All() {
		outcomes = append(outcomes, execution.LevelOutcome{
			Plan: due.Identity, LevelID: level.Definition().LevelID, SeriesIdentityDigest: series,
			Record:  execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()},
			Outcome: kind, ReasonCode: reason,
		})
	}
	return outcomes
}

// answeredInPart is whether a PRIMARY of the series was answered in part
// (execution.NamedInputBinding.AnsweredInPart).
func answeredInPart(inputs []execution.SeriesEvaluationInputRequest) bool {
	return slices.ContainsFunc(inputs, func(input execution.SeriesEvaluationInputRequest) bool {
		return slices.ContainsFunc(input.Inputs, func(binding execution.NamedInputBinding) bool { return binding.AnsweredInPart })
	})
}

// notJudgedAbsent is, for a group with no data at this round, the source times
// of the rounds it has had none for. Each of those that judged the group wrote
// it a point, so one without a point is a round that could not say whether it
// reported: answered in part, which leaves no marker, or cut short. Zero for
// any other record.
func notJudgedAbsent(inputs []execution.SeriesEvaluationInputRequest, due execution.DuePlan, record execution.RecordView) (from, through int64) {
	if len(inputs) == 0 || inputs[0].Kind != execution.SeriesKindNoData {
		return 0, 0
	}
	periods, err := strconv.ParseInt(string(record.Values()[contract.NoDataPeriodFactField]), 10, 64)
	if err != nil || periods <= 0 {
		return 0, 0
	}
	return max(record.SourceTime()-(periods-1)*due.ScheduleSpec.EvaluationIntervalSeconds, 1), record.SourceTime()
}

// commonPrimaryRecords is the one record set every Level's PRIMARY view
// shares. It counts no records against a budget of its own. A fixed 500 per
// series did once, which refused every evaluation of a Plan whose window holds
// more points -- an hourly window at a ten-second step, a day at a minute --
// while the compiler had admitted it. The records are in memory before they
// get here, already bounded where they are decoded (the provider's record
// cap, from its body bytes) and held (the coordinator's retained bytes); a
// count per series bounded nothing those do not.
func commonPrimaryRecords(inputs []execution.SeriesEvaluationInputRequest) ([]execution.RecordView, error) {
	return commonPrimaryRecordsOf(inputs, false)
}

// commonPrimaryRecordsOf is commonPrimaryRecords for a round partial says is
// a provable PARTIAL one (provablePartialRound): a PRIMARY come back PARTIAL
// is read as one come back whole.
func commonPrimaryRecordsOf(inputs []execution.SeriesEvaluationInputRequest, partial bool) ([]execution.RecordView, error) {
	var canonical []execution.RecordView
	for _, input := range inputs {
		var primary *execution.DatasetView
		for _, binding := range input.Inputs {
			if binding.Role == execution.InputRolePrimary {
				if primary != nil {
					return nil, errors.New("alarmd evaluation: duplicate PRIMARY named input")
				}
				whole := binding.Completeness == execution.CompletenessFull && binding.Disposition == execution.AccessAvailable
				if !(whole || partial && binding.Completeness == execution.CompletenessPartial) ||
					binding.Dataset == nil || binding.View == nil || !binding.View.Uses(binding.Dataset) {
					return nil, errors.New("alarmd evaluation: PRIMARY named input is not FULL and available")
				}
				primary = binding.View
			}
		}
		if primary == nil {
			return nil, errors.New("alarmd evaluation: PRIMARY named input is missing")
		}
		records := make([]execution.RecordView, primary.Len())
		for index := range records {
			record, ok := primary.Record(index)
			if !ok || execution.SeriesIdentityDigest(record.DimensionIdentityDigest()) != input.SeriesIdentity {
				return nil, errors.New("alarmd evaluation: PRIMARY record differs from named-input series")
			}
			records[index] = record
		}
		records, err := withMultiDetectRounds(input, records)
		if err != nil {
			return nil, err
		}
		sort.Slice(records, func(i, j int) bool {
			if records[i].SourceTime() == records[j].SourceTime() {
				return records[i].RecordID() < records[j].RecordID()
			}
			return records[i].SourceTime() < records[j].SourceTime()
		})
		if canonical == nil {
			canonical = records
			continue
		}
		if !sameRecords(canonical, records) {
			return nil, errors.New("alarmd evaluation: Level PRIMARY views do not share one exact record set")
		}
	}
	return canonical, nil
}

func sameRecords(left, right []execution.RecordView) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].RecordID() != right[index].RecordID() || left[index].SourceTime() != right[index].SourceTime() ||
			left[index].BusinessID() != right[index].BusinessID() || left[index].ReceivedTime() != right[index].ReceivedTime() ||
			!reflect.DeepEqual(left[index].CollectionTime(), right[index].CollectionTime()) ||
			!reflect.DeepEqual(left[index].DimensionIdentity(), right[index].DimensionIdentity()) ||
			!reflect.DeepEqual(left[index].Values(), right[index].Values()) || !reflect.DeepEqual(left[index].Dimensions(), right[index].Dimensions()) {
			return false
		}
	}
	return true
}

// planLevelRequirements is the only place phase two builds the window
// requirements of a Plan. The retention facts come from the one derivation the
// store also writes its TTL from, so a window can never prune to a horizon the
// stored key is allowed to expire inside: building them here a second time,
// with a different interval or lateness tolerance, is exactly what would invert
// that ordering.
func planLevelRequirements(plan *strategy.CompiledPlan) ([]state.LevelRequirement, error) {
	retention, err := execution.DeriveStateRetentionRequirement(plan)
	if err != nil {
		return nil, err
	}
	levels := plan.Levels()
	if len(retention) != levels.Len() {
		return nil, errors.New("alarmd evaluation: Plan retention is not aligned with its Levels")
	}
	requirements := make([]state.LevelRequirement, levels.Len())
	for index, level := range levels.All() {
		if retention[index].LevelID != level.Definition().LevelID {
			return nil, errors.New("alarmd evaluation: Plan retention is not aligned with its Levels")
		}
		requirements[index] = state.NewLevelRequirement(
			retention[index], level.Fingerprints().Detect, level.RequiredDetectHistoryPoints(),
		)
	}
	return requirements, nil
}

// guardConvergenceAllowed reports, per Level, whether the loaded history
// already forms the required full window at the last processed record, so a
// WARMING or GAPPED Level guard may converge on the next FULL record. A Level
// whose live window still lacks points stays guarded.
//
// It returns the window it built as well: the Plan's Level requirements with
// the loaded history applied, which is exactly the window the first record
// of this series starts from. Only read here, never written, so the first
// record takes it rather than building it again -- the second build was a
// whole copy of the history, per series per round. The window is built here
// whatever the Levels' states, so every error the loaded history can raise
// is raised where it was, on every path, the constrained ones included.
func guardConvergenceAllowed(view execution.RuntimeStateView, plan *strategy.CompiledPlan) (map[uint32]bool, *state.Window, error) {
	levels := plan.Levels()
	allowed := make(map[uint32]bool, levels.Len())
	requirements, err := planLevelRequirements(plan)
	if err != nil {
		return nil, nil, err
	}
	window, err := state.NewWindow(requirements)
	if err != nil {
		return nil, nil, err
	}
	if len(view.History) > 0 {
		if _, err = window.Apply(toStatePoints(view.History)); err != nil {
			return nil, nil, err
		}
	}
	for _, level := range levels.All() {
		current, found := levelState(view, level.Definition().LevelID)
		if !found || current.LastProcessedEventTime <= 0 ||
			(current.HistoryCompleteness != execution.HistoryWarming && current.HistoryCompleteness != execution.HistoryGapped) {
			continue
		}
		history, found := window.History(level.Definition().LevelID)
		if !found {
			continue
		}
		summary := history.Summarize(current.LastProcessedEventTime, level.RequiredDetectHistoryPoints())
		allowed[level.Definition().LevelID] = summary.Completeness == state.HistoryFull
	}
	return allowed, window, nil
}

// zeroCountIsNoObservation says a zero in this plan's records is no
// observation (trigger.EvaluationRequestV2.ZeroCountIsNoObservation): the
// plan's primary says so (DataRequirement.ZeroIsNoObservation). A grouped
// log count's zero is a group whose source had documents and none matched,
// which is an observation, and recovers as before.
func zeroCountIsNoObservation(requirements []execution.DataRequirement, plan execution.PlanIdentity) bool {
	for _, requirement := range requirements {
		if requirement.Role != execution.InputRolePrimary || !requirement.ZeroIsNoObservation {
			continue
		}
		for _, consumer := range requirement.Consumers {
			if consumer.Consumer.Plan == plan {
				return true
			}
		}
	}
	return false
}

func (e *Evaluator) constrainedRecord(request execution.EvaluationRequest, due execution.DuePlan, record execution.RecordView, view execution.RuntimeStateView) (recordResult, error) {
	kind := execution.LevelOutcomeUnknown
	if view.Status == execution.StateDeterministicInvalid {
		kind = execution.LevelOutcomeTerminal
	}
	// Counted where the record is turned away, not where the windows are
	// summarised: this is the one place that knows a series produced Level
	// outcomes without an evaluation behind them, and the coverage a reader
	// sees is otherwise silent about it.
	out := recordResult{coverage: execution.HistoryCoverage{Constrained: 1}}
	for _, l := range due.CompiledPlan.Levels().All() {
		out.outcomes = append(out.outcomes, execution.LevelOutcome{Plan: due.Identity, LevelID: l.Definition().LevelID, SeriesIdentityDigest: view.Identity.SeriesIdentityDigest, Record: execution.RecordAnchor{RecordID: record.RecordID(), SourceTime: record.SourceTime()}, Outcome: kind, ReasonCode: view.ReasonCode})
	}
	return out, nil
}

type historyView struct {
	state.HistoryView
	completeness string
	// undecided are the source times, rising, at which the stored history or
	// this record holds a point the Level could not use: the undecided rounds
	// of a Level joined strictly, the Levels that read them (CountUnusable).
	// Empty for every other Level.
	undecided []int64
}

// CountUnusable counts the positions in the range holding a point the Level
// could not use and no point it could. Read off the stored history and the
// record, not the window: the window keeps only points some Level could use,
// and at an undecided round of an item detected over several inputs no Level
// can - the Levels share their inputs, and an input with nothing to judge
// at the round leaves every Level undecided alike - so the window holds a
// hole there.
func (h historyView) CountUnusable(fromTime, untilTime int64) uint32 {
	var count uint32
	for index := sort.Search(len(h.undecided), func(i int) bool { return h.undecided[i] >= fromTime }); index < len(h.undecided) && h.undecided[index] <= untilTime; index++ {
		if h.HistoryView.CountObserved(h.undecided[index], h.undecided[index]) == 0 {
			count++
		}
	}
	return count
}

// undecidedTimes is the source times at which the stored history or the
// record's own facts hold a point of the Level it could not use, rising, for a
// Level joined strictly; nil for any other.
func undecidedTimes(level strategy.CompiledLevel, history []execution.StateHistoryPoint, record execution.RecordView, facts []detect.LevelFact) []int64 {
	if level.Connector() != contract.LevelConnectorStrictAND {
		return nil
	}
	levelID := level.Definition().LevelID
	var times []int64
	for _, point := range history {
		for _, fact := range point.Levels {
			if fact.LevelID == levelID && fact.Result == execution.LevelFactUnavailable {
				times = append(times, point.SourceTime)
			}
		}
	}
	for _, fact := range facts {
		if fact.Definition.LevelID == levelID && fact.Result == detect.FactResultUnavailable {
			times = append(times, record.SourceTime())
		}
	}
	slices.Sort(times)
	return slices.Compact(times)
}

func (h historyView) Summarize(t int64, n uint32) trigger.HistorySummary {
	summary, _ := h.summarizeHoles(context.Background(), t, n, 0)
	return summary
}

// summarizeHoles is Summarize with the holes named from the same walk. The
// forced completeness is applied here and only here, so the counts the
// trigger reads and the holes the coverage names are one walk's answer.
func (h historyView) summarizeHoles(ctx context.Context, t int64, n uint32, limit int) (trigger.HistorySummary, state.WindowHoles) {
	s, holes := h.HistoryView.SummarizeHolesContext(ctx, t, n, limit)
	c := h.completeness
	if c == "" {
		c = string(s.Completeness)
	}
	return trigger.HistorySummary{Completeness: c, WindowStart: s.WindowStart, WindowEnd: s.WindowEnd,
		ValidPositions: s.ValidPositions, RequiredPositions: s.RequiredPositions,
		AnomalyCount: s.AnomalyCount, AnomalyDigest: s.AnomalyDigest}, holes
}

// lastRealPointAfter is a Level's last real point once this record is
// applied: the record's own source time when its outcome says the value is a
// real point (trigger.LevelOutcomeV2.RealPoint), the stored one otherwise,
// and never earlier than the stored one. While a read gap of the Level is
// open the record counts as a real point whatever its value: a round nobody
// read may have held one - an event inside the widened range is answered
// only as the accepted window's record - and a clock run from the point
// before it would end the alert early. That can only delay an end. Kept
// only for a Level whose absence is tracked (absenceTracked), which is the
// one reader; every other Level writes zero, so its state stays the bytes it
// was.
func lastRealPointAfter(request execution.EvaluationRequest, due execution.DuePlan, view execution.RuntimeStateView,
	record execution.RecordView, outcomes []trigger.LevelOutcomeV2, levelID uint32) int64 {
	if !absenceTracked(request, due.CompiledPlan, levelID) {
		return 0
	}
	gaps := request.Gaps
	stored := int64(0)
	if level, found := levelState(view, levelID); found {
		stored = level.LastRealPointTime
	}
	_, _, _, gapOpen := gapCompleteness(gaps, due, levelID)
	for _, outcome := range outcomes {
		if outcome.LevelID == levelID && (outcome.RealPoint || gapOpen) {
			return max(stored, record.SourceTime())
		}
	}
	return stored
}

// noDataEndUpdates is what one record says about the no-data end index: for
// each Level written to end on no data, whether its alert is open after this
// round - opened this round, or held by the consumer's set and not recovered
// now - with the alert's fingerprint, the series' alert dimensions and its
// last real point. None where the Plan names no alert identity or has no
// consumer's set to judge by (a Plan that publishes no RECOVERY message), and
// none for a Level whose last real point is not known: it cannot be timed,
// and the round that brings a real point writes it. A global business
// Plan's entry keeps the business the record is attributed to, as its
// events are (attributeBusiness).
//
// A Level absence closes (strategy.AbsenceStaleClose) is timed from the
// series' last record, decided or not, as the platform times it from the
// dimension's last check: the series is there, and what is closed is an alert
// whose series is not. It says so every round the series' alert is in alarmd's
// record or holds an entry already (EvaluationRequest.AbsenceHeld).
func (e *Evaluator) noDataEndUpdates(request execution.EvaluationRequest, due execution.DuePlan, record execution.RecordView,
	view execution.RuntimeStateView, outcomes []trigger.LevelOutcomeV2) []execution.NoDataEndUpdate {
	plan := due.CompiledPlan
	identity := plan.OutputIdentity()
	ref := plan.StrategyRef()
	if identity == nil || ref.SnapshotRevision <= 0 || request.OpenAlerts == nil {
		return nil
	}
	var updates []execution.NoDataEndUpdate
	var dimensions map[string]json.RawMessage
	fingerprint, attributed := "", ""
	// alarmd's own record of the strategy's open alerts (016 B16 section 10):
	// a round of a series that decided nothing need not keep a stale close's
	// entry for an alert the record says is not open - nor, where it holds
	// none, compute the series' fingerprint at all.
	var episodes map[string]struct{}
	episodesKnown := false
	if word, ok := request.OpenAlerts.(execution.OpenEpisodeWord); ok {
		episodes, episodesKnown = word.OpenEpisodes(due.Identity.TenantID, ref.StrategyID)
	}
	for _, outcome := range outcomes {
		if !absenceTracked(request, plan, outcome.LevelID) {
			continue
		}
		stale := plan.AbsenceTracking(outcome.LevelID) == strategy.AbsenceStaleClose
		if !stale && outcome.Result == "" && !outcome.RealPoint {
			continue
		}
		// A round that decides the alert - opens it, or ends it - keeps its
		// entry whatever the record says yet; any other asks the consumer's
		// set, and the record answers first.
		decides := outcome.Result == contract.LevelResultAbnormal || outcome.Result == contract.LevelResultRecovery
		unopened := !decides && episodesKnown && stale
		if unopened && len(episodes) == 0 && len(request.AbsenceHeld) == 0 {
			continue
		}
		if fingerprint == "" {
			dimensions = alertDimensions(record.Dimensions(), request.HostOverlay)
			computed, err := contract.MonitorDedupeMD5(ref.StrategyID, due.Identity.BusinessID, dimensions, *identity)
			if err != nil {
				return nil
			}
			fingerprint = computed
			if attribution, global := e.businessAttribution(plan, due.Identity.TenantID, due.Identity.BusinessID, dimensions); global {
				attributed = attribution.BusinessID
			}
		}
		if unopened {
			_, open := episodes[fingerprint]
			if _, held := request.AbsenceHeld[fingerprint]; !open && !held {
				continue
			}
		}
		last := lastRealPointAfter(request, due, view, record, outcomes, outcome.LevelID)
		if stale {
			last = max(last, record.SourceTime())
		}
		if last <= 0 {
			continue
		}
		open, judged := true, true
		switch outcome.Result {
		case contract.LevelResultAbnormal:
		case contract.LevelResultRecovery:
			open = false
		default:
			open, judged = false, false
			if judge, ok := request.OpenAlerts.(execution.OpenAlertJudge); ok {
				open, judged = judge.Holds(due.Identity.TenantID, ref.StrategyID, fingerprint)
			}
		}
		updates = append(updates, execution.NoDataEndUpdate{Open: open, Judged: judged, Entry: execution.NoDataEndEntry{
			Series: execution.SeriesIdentityDigest(record.DimensionIdentityDigest()), LevelID: outcome.LevelID,
			Fingerprint: fingerprint, Dimensions: dimensions, LastRealPoint: last, AttributedBusinessID: attributed}})
	}
	return updates
}

// absenceTracked is whether a round keeps what a Level's absence is timed
// from - its last real point, and its entry in the no-data end index
// (strategy.AbsenceTracking): a Level written to end on no data always, as the
// trigger times a present series' end from it whatever the consumer's set; a
// Level absence closes only beside a consumer's set that is linked
// (execution.OpenAlertLink), the one whose index a round reads - elsewhere
// nothing would read it, and the State keeps the bytes it was.
func absenceTracked(request execution.EvaluationRequest, plan *strategy.CompiledPlan, levelID uint32) bool {
	switch plan.AbsenceTracking(levelID) {
	case strategy.AbsenceNoDataEnd:
		return true
	case strategy.AbsenceStaleClose:
		if request.OpenAlerts == nil {
			return false
		}
		link, ok := request.OpenAlerts.(execution.OpenAlertLink)
		return !ok || link.Linked()
	}
	return false
}

// observedValues is what a record's event observed: the record's own values,
// or for an item detected over several inputs each input's value at the
// record's time, by the input's reference, read off that input's own record
// (015 F1 section 7). Such an event carries no value under "value": a reader
// that would compare one value against every input's threshold finds none
// and words the decision from the event's content instead. An input with no
// point there is left out - its round is undecided and sends no event.
func observedValues(plan *strategy.CompiledPlan, bindings []execution.NamedInputBinding, record execution.RecordView) map[string]json.RawMessage {
	if plan == nil {
		return record.Values()
	}
	for _, level := range plan.Levels().All() {
		if level.Connector() != contract.LevelConnectorStrictAND {
			continue
		}
		values := make(map[string]json.RawMessage, level.Algorithms().Len())
		for _, algorithm := range level.Algorithms().All() {
			input, _, ok := algorithm.MultiDetectInput()
			dataset, spec, _, found := algorithm.MultiDetectThreshold()
			if !ok || !found {
				continue
			}
			// The field the algorithm judges the input's point by.
			field := spec.ValueRef()
			if field == "" {
				field = "value"
			}
			for _, binding := range bindings {
				if string(binding.DatasetName) != dataset || binding.View == nil {
					continue
				}
				for index := 0; index < binding.View.Len(); index++ {
					point, exists := binding.View.Record(index)
					if !exists || point.SourceTime() != record.SourceTime() {
						continue
					}
					if value, has := point.Value(field); has {
						values[input.Ref] = value
					}
				}
			}
		}
		return values
	}
	return record.Values()
}

// undecidedReason is why a round of an item detected over several inputs
// could not be decided: an input the round did not read whole - PARTIAL, or
// not at all, the fold of the Level's incomplete inputs naming which - or,
// all of them whole, one holding nothing of the series. The round's inputs
// decide it, not the first one detection met unread: an input back PARTIAL
// is the round's reason whatever else is missing (015 F1 D3).
func undecidedReason(bindings []execution.NamedInputBinding, plan execution.PlanIdentity, levelID uint32) observability.MultiDetectUndecidedReason {
	folded, proposed := execution.RoundGuardReasonForLevel(bindings, plan, levelID)
	switch {
	case !proposed:
		return observability.MultiDetectUndecidedInputMissing
	case folded == execution.ReasonCode(contract.ReasonQueryPartial):
		return observability.MultiDetectUndecidedInputPartial
	default:
		return observability.MultiDetectUndecidedInputError
	}
}

// strictLevel says whether the Level is one of an item detected over several
// inputs: joined strictly, which the strategy compiler allows such a Level
// alone and requires of it.
func strictLevel(plan *strategy.CompiledPlan, levelID uint32) bool {
	if plan == nil {
		return false
	}
	for _, level := range plan.Levels().All() {
		if level.Definition().LevelID == levelID {
			return level.Connector() == contract.LevelConnectorStrictAND
		}
	}
	return false
}

func levelState(v execution.RuntimeStateView, id uint32) (execution.RuntimeLevelStateView, bool) {
	for _, l := range v.Levels {
		if l.LevelID == id {
			return l, true
		}
	}
	return execution.RuntimeLevelStateView{}, false
}

// gapCompleteness is the completeness a loaded gap marker forces on the
// Level, the scope's reason and where that reason came from (the Slot that
// opened the scope).
func gapCompleteness(gaps execution.GapLoadResult, due execution.DuePlan, levelID uint32) (string, execution.ReasonCode, execution.ReasonOrigin, bool) {
	gap, ok := gaps.Find(due.GapIdentity())
	if !ok || gap.Status != execution.GapFound {
		return "", "", execution.ReasonOrigin{}, false
	}
	for _, scope := range gap.Scopes {
		if !scope.Scope.HasLevel || scope.Scope.LevelID == levelID {
			if scope.Status == execution.GapStatusGapped {
				return trigger.HistoryGapped, scope.ReasonCode, scope.ReasonOrigin(), true
			}
			return trigger.HistoryWarming, scope.ReasonCode, scope.ReasonOrigin(), true
		}
	}
	return "", "", execution.ReasonOrigin{}, false
}

// applyProvisional is the window the next record of this Slot reads: what the
// store would hold if this mutation landed. It materializes the merge, which
// is why the caller only asks for it when there is a next record.
func applyProvisional(view execution.RuntimeStateView, mutation execution.StateMutation) (execution.RuntimeStateView, error) {
	merged, err := execution.MergedHistory(mutation.BaseHistory, mutation.Points, mutation.RetentionPoints)
	if err != nil {
		return execution.RuntimeStateView{}, err
	}
	view.BlobRevision = mutation.ExpectedBlobRevision
	view.History = merged
	view.Levels = make([]execution.RuntimeLevelStateView, len(mutation.Levels))
	for i, l := range mutation.Levels {
		view.Levels[i] = execution.RuntimeLevelStateView{LevelID: l.LevelID, LevelStateCompatibility: l.LevelStateCompatibility, HistoryCompleteness: l.HistoryCompleteness, GapReasonCode: l.GapReasonCode, WarmupRequirementRef: l.WarmupRequirementRef, LastProcessedEventTime: l.LastProcessedEventTime,
			GapReasonOriginSlot: l.GapReasonOriginSlot, LastRealPointTime: l.LastRealPointTime}
	}
	view.SeriesGuard = mutation.SeriesGuard
	return view, nil
}

func effectiveFact(h execution.InternalExecutionHeader, p execution.PlanIdentity, l uint32, s execution.SeriesIdentityDigest) (strategy.EffectiveTimeFact, bool) {
	for _, f := range h.EffectiveTimeFacts {
		if f.Consumer.Plan == p && f.Consumer.LevelID == l && f.SeriesIdentity == s {
			return f.Fact, true
		}
	}
	return strategy.EffectiveTimeFact{}, false
}

func toStatePoints(in []execution.StateHistoryPoint) []state.StatePoint {
	out := make([]state.StatePoint, len(in))
	for i, p := range in {
		out[i] = state.StatePoint{RecordID: p.RecordID, SourceTime: p.SourceTime, Levels: make([]state.PointLevelFact, len(p.Levels))}
		for j, l := range p.Levels {
			out[i].Levels[j] = state.PointLevelFact{LevelID: l.LevelID, DetectFingerprint: l.DetectFingerprint, Result: stateFact(string(l.Result))}
		}
	}
	return out
}

func stateFact(v string) state.LevelFactResult {
	switch v {
	case detect.FactResultAnomalous:
		return state.LevelFactAnomalous
	case detect.FactResultNormal:
		return state.LevelFactNormal
	case detect.FactResultError:
		return state.LevelFactError
	default:
		return state.LevelFactUnavailable
	}
}

// unknownOnlyForItsHistory says whether the trigger left a Level UNKNOWN only
// because its window's history is short - WARMING or GAPPED - and not because
// this record could not be judged. Only then is an UNKNOWN under a standing
// guard the guard's tail: the record advances State, the guard's warmup
// counts it, and the Level is decided once enough such rounds pass.
//
// The trigger's other UNKNOWNs are this record's own: a detection fact it
// could not use (a dependency point missing for this series although the
// query answered) or an EffectiveTime it could not resolve. Neither advances
// State, so a guard over them never warms, and calling them warming would say
// "nothing to do" for as long as the point stays missing. The trigger sets
// HistoryCompleteness on an UNKNOWN only on the history path; the others
// return before it.
func unknownOnlyForItsHistory(outcome trigger.LevelOutcomeV2) bool {
	return outcome.HistoryCompleteness != ""
}

// guardStaysActive reports whether the durable Level guard survives this
// record: the Level does not advance State, or it advances with a WARMING or
// GAPPED history, which buildMutation writes under the guard reason. The
// completeness derivation mirrors buildMutation exactly.
func guardStaysActive(outcome trigger.LevelOutcomeV2, summary execution.HistoryCompleteness) bool {
	if outcome.StateDisposition != trigger.StateAdvance {
		return true
	}
	completeness := summary
	if completeness == "" {
		completeness = execution.HistoryWarming
	}
	if outcome.HistoryCompleteness != "" {
		completeness = execution.HistoryCompleteness(outcome.HistoryCompleteness)
	}
	return completeness == execution.HistoryWarming || completeness == execution.HistoryGapped
}

// evaluationBindings is every named input the request binds, across its
// series requests, which is the set the result contract judges a Level's
// inputs by; the predicate filters it to one Plan and Level itself.
// primaryReadEnd is where the current Slot's own read of the Plan's primary
// input ends, exclusive: the Slot's evaluation time plus the primary
// requirement's EndOffsetSeconds - the field the query window's end is
// resolved from, minus the query delay (controlplane buildRequirements). The
// newest such end when several Levels of the Plan read a primary; zero, which
// the trigger reads as nothing settled, when the header names none. That
// cannot happen on the production path: every due Level has exactly one
// PRIMARY requirement (execution/named_input_request.go, the worker's
// named-input index), so zero is only a header built without them.
//
// The newest end across Levels holds because a Plan's Levels share one
// primary read today: one query, one window. If Levels ever read different
// primaries, the end must become per Level.
func primaryReadEnd(header execution.InternalExecutionHeader, plan execution.PlanIdentity) int64 {
	evaluationTime := int64(header.Contract.Slot.EvaluationTime)
	end := int64(0)
	for _, requirement := range header.Requirements {
		if requirement.Role != execution.InputRolePrimary {
			continue
		}
		for _, consumer := range requirement.Consumers {
			if consumer.Consumer.Plan != plan {
				continue
			}
			candidate := evaluationTime + requirement.RelativeWindow.EndOffsetSeconds
			if !requirement.RelativeWindow.HalfOpen {
				candidate++
			}
			end = max(end, min(candidate, evaluationTime))
		}
	}
	return max(end, 0)
}

func evaluationBindings(request execution.EvaluationRequest) []execution.NamedInputBinding {
	var bindings []execution.NamedInputBinding
	for _, input := range request.Inputs {
		bindings = append(bindings, input.Inputs...)
	}
	return bindings
}

// durableGuards is the guard each Level is held by before this record: its
// reason and where that reason came from.
type durableGuards struct {
	reasons map[uint32]execution.ReasonCode
	origins map[uint32]execution.ReasonOrigin
}

// originFor is the origin a Level written with completeness and reason
// carries. The origin is written once, when the guard is first stamped:
//
//   - a Level that holds no guard has none;
//   - a guard already up for this reason - the durable guard, from the
//     Level's state or the gap marker - keeps the origin it has, which is
//     none for a guard stamped without one; nothing invents one later;
//   - anything else is this record stamping a guard: this Slot, this reason.
func (guards durableGuards) originFor(view execution.RuntimeStateView, slot execution.EvaluationTime, levelID uint32,
	completeness execution.HistoryCompleteness, reason execution.ReasonCode) execution.ReasonOrigin {
	if completeness != execution.HistoryWarming && completeness != execution.HistoryGapped {
		return execution.ReasonOrigin{}
	}
	if durable, found := guards.reasons[levelID]; found && durable == reason {
		return guards.origins[levelID]
	}
	if current, found := levelState(view, levelID); found && current.GapReasonCode == reason &&
		(current.HistoryCompleteness == execution.HistoryWarming || current.HistoryCompleteness == execution.HistoryGapped) {
		return current.ReasonOrigin()
	}
	return execution.StampReasonOrigin(slot, reason)
}

func buildMutation(request execution.EvaluationRequest, due execution.DuePlan, record execution.RecordView, view execution.RuntimeStateView, facts []detect.LevelFact, outcomes []trigger.LevelOutcomeV2, summaries map[uint32]execution.HistoryCompleteness, guards durableGuards, missingInputGuards map[uint32]execution.ReasonCode) (execution.StateMutation, error) {
	refs, err := execution.LevelContractRefsFor(due, view.Levels)
	if err != nil {
		return execution.StateMutation{}, err
	}
	durableGuardReasons := guards.reasons
	slot := request.Header.Contract.Slot.EvaluationTime
	levels := make([]execution.RuntimeLevelStateMutation, len(refs))
	lastReal := func(levelID uint32) int64 {
		return lastRealPointAfter(request, due, view, record, outcomes, levelID)
	}
	for i, r := range refs {
		if reason, missing := missingInputGuards[r.LevelID]; missing {
			levels[i] = execution.RuntimeLevelStateMutation{LevelID: r.LevelID, LevelStateCompatibility: r.LevelStateCompatibility, HistoryCompleteness: execution.HistoryGapped, GapReasonCode: reason, WarmupRequirementRef: r.WarmupRequirementRef, LastProcessedEventTime: record.SourceTime(), LastRealPointTime: lastReal(r.LevelID)}.
				WithReasonOrigin(guards.originFor(view, slot, r.LevelID, execution.HistoryGapped, reason))
			continue
		}
		advances := false
		for _, outcome := range outcomes {
			if outcome.LevelID == r.LevelID && outcome.StateDisposition == trigger.StateAdvance {
				advances = true
				break
			}
		}
		if !advances {
			if current, found := levelState(view, r.LevelID); found {
				// Carried as it is, origin and all.
				levels[i] = execution.RuntimeLevelStateMutation{LevelID: r.LevelID, LevelStateCompatibility: r.LevelStateCompatibility, HistoryCompleteness: current.HistoryCompleteness, GapReasonCode: current.GapReasonCode, WarmupRequirementRef: r.WarmupRequirementRef, LastProcessedEventTime: current.LastProcessedEventTime, LastRealPointTime: lastReal(r.LevelID)}
				if current.HistoryCompleteness == execution.HistoryWarming || current.HistoryCompleteness == execution.HistoryGapped {
					levels[i] = levels[i].WithReasonOrigin(current.ReasonOrigin())
				}
				continue
			}
			levels[i] = execution.RuntimeLevelStateMutation{LevelID: r.LevelID, LevelStateCompatibility: r.LevelStateCompatibility, HistoryCompleteness: execution.HistoryWarming, GapReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming), WarmupRequirementRef: r.WarmupRequirementRef, LastRealPointTime: lastReal(r.LevelID)}.
				WithReasonOrigin(execution.StampReasonOrigin(slot, execution.ReasonCode(contract.ReasonHistoryWarming)))
			continue
		}
		completeness := summaries[r.LevelID]
		if completeness == "" {
			completeness = execution.HistoryWarming
		}
		for _, outcome := range outcomes {
			if outcome.LevelID == r.LevelID && outcome.HistoryCompleteness != "" {
				completeness = execution.HistoryCompleteness(outcome.HistoryCompleteness)
			}
		}
		// The reason follows the completeness, whichever of the two decided
		// it: the trigger's outcome when it evaluated the Level, the summary
		// alone when it did not. A Level suppressed by its effective time
		// still advances its history, and the trigger returns before it
		// says anything about the window; deriving the reason only from what
		// the trigger said left such a Level WARMING with no reason, which
		// the state contract refuses - every Slot of every strategy outside
		// its hours, from the first one whose window was not yet full.
		var reason execution.ReasonCode
		switch completeness {
		case execution.HistoryWarming:
			reason = execution.ReasonCode(contract.ReasonHistoryWarming)
		case execution.HistoryGapped:
			reason = execution.ReasonCode(contract.ReasonHistoryGapped)
		}
		if guarded, found := durableGuardReasons[r.LevelID]; found &&
			(completeness == execution.HistoryWarming || completeness == execution.HistoryGapped) {
			reason = guarded
		}
		levels[i] = execution.RuntimeLevelStateMutation{LevelID: r.LevelID, LevelStateCompatibility: r.LevelStateCompatibility, HistoryCompleteness: completeness, GapReasonCode: reason, WarmupRequirementRef: r.WarmupRequirementRef, LastProcessedEventTime: record.SourceTime(), LastRealPointTime: lastReal(r.LevelID)}.
			WithReasonOrigin(guards.originFor(view, slot, r.LevelID, completeness, reason))
	}
	advancing := make(map[uint32]bool, len(outcomes))
	for _, outcome := range outcomes {
		advancing[outcome.LevelID] = outcome.StateDisposition == trigger.StateAdvance
	}
	lf := make([]execution.StateLevelFact, 0, len(facts))
	for _, f := range facts {
		_, missing := missingInputGuards[f.Definition.LevelID]
		if advancing[f.Definition.LevelID] || missing {
			lf = append(lf, execution.StateLevelFact{LevelID: f.Definition.LevelID, DetectFingerprint: f.DetectFingerprint, Result: execution.LevelFactResult(f.Result)})
		}
	}
	point, err := deltaHistoryPoint(view.History, execution.StateHistoryPoint{
		RecordID: record.RecordID(), SourceTime: record.SourceTime(), Levels: lf})
	if err != nil {
		return execution.StateMutation{}, err
	}
	retain := planRetentionPoints(due)
	version, versionErr := execution.BuildApplyVersion(request.Header.Contract, due.StateApplyEpoch)
	if versionErr != nil {
		return execution.StateMutation{}, versionErr
	}
	// Provisional: only the mutation that survives the series is digested, by
	// evaluateSeriesWith, once its full affected-record set is known.
	//
	// One point, not the window. The record this write leaves behind is the
	// loaded history with this point merged in, bounded by the retention, and
	// the store builds it while it serializes - see execution.WalkMergedHistory.
	return execution.BuildProvisionalStateMutation(execution.StateMutation{Identity: view.Identity, ExpectedBlobRevision: view.BlobRevision, ApplyVersion: version, AffectedRecords: []execution.RecordAnchor{{RecordID: record.RecordID(), SourceTime: record.SourceTime()}}, Levels: levels, Points: []execution.StateHistoryPoint{point}, RetentionPoints: retain, BaseHistory: view.History})
}

// planRetentionPoints is the bound in force for this Plan's record: the
// largest any of its Levels asks for, since one record holds every Level's
// window. Derived here and asserted equal by the result contract, which reads
// the compiled Plan the same way, so the mutation cannot carry a bound the
// Plan does not ask for.
func planRetentionPoints(due execution.DuePlan) uint32 {
	var retain uint32
	if due.CompiledPlan == nil {
		return 0
	}
	for _, l := range due.CompiledPlan.Levels().All() {
		if l.StateRequirement().RetentionPoints > retain {
			retain = l.StateRequirement().RetentionPoints
		}
	}
	return retain
}

// appendHistoryPoint places a freshly evaluated point into the loaded history
// instead of appending it unconditionally.
//
// The history is validated as strictly increasing by (SourceTime, RecordID),
// equality included, so an unconditional append turns any re-evaluation of a
// record the history already holds into a rejected state mutation - the process
// reports its own write as invalid. That is what a restart produces: a Slot
// evaluates a record and writes the state, the process stops before the Slot is
// recorded as finished, and the record is evaluated once more on the way back.
// The observed error was "state history points must be uniquely ordered", every
// occurrence inside a restart window, clearing on its own once the window
// passed.
//
// The rule is the one state/window.go already applies to the live window: a
// point that shares a SourceTime with a stored point is the same point, so the
// Level facts merge and no second point appears. Two different records claiming
// one SourceTime are a record identity conflict, which is named rather than
// left to surface as a broken invariant. Anything else keeps its position by
// SourceTime, so a record that arrives out of order lands where it belongs.
func appendHistoryPoint(history []execution.StateHistoryPoint, point execution.StateHistoryPoint) ([]execution.StateHistoryPoint, error) {
	placed, err := deltaHistoryPoint(history, point)
	if err != nil {
		return nil, err
	}
	return execution.MergedHistory(history, []execution.StateHistoryPoint{placed}, 0)
}

// deltaHistoryPoint is the same rule stated as one point rather than a window:
// what this round adds at this source time, which is the fresh point itself
// unless the history already holds that position, in which case it is the
// stored facts and the fresh ones together.
//
// The mutation carries this and the store merges it back, so the disagreement
// between a stored fact and a fresh one for the same record has to be named
// here - the store sees the merged point and can no longer tell that two
// evaluations of one record disagreed about a Level.
func deltaHistoryPoint(history []execution.StateHistoryPoint, point execution.StateHistoryPoint) (execution.StateHistoryPoint, error) {
	position := sort.Search(len(history), func(index int) bool { return history[index].SourceTime >= point.SourceTime })
	if position == len(history) || history[position].SourceTime != point.SourceTime {
		return point, nil
	}
	if history[position].RecordID != point.RecordID {
		return execution.StateHistoryPoint{}, &namedEvaluationError{code: "STATE_RECORD_IDENTITY_CONFLICT",
			err: fmt.Errorf("alarmd evaluation: record identity conflict at source time %d", point.SourceTime)}
	}
	levels, err := mergeLevelFacts(history[position].Levels, point.Levels)
	if err != nil {
		return execution.StateHistoryPoint{}, err
	}
	point.Levels = levels
	return point, nil
}

// mergeLevelFacts keeps one fact per Level. A Level the stored point already
// carries must agree with the fresh evaluation of the same record: the same
// record under the same Level cannot be both anomalous and not, and silently
// preferring either side would make the state depend on how many times the
// record happened to be evaluated.
func mergeLevelFacts(stored, fresh []execution.StateLevelFact) ([]execution.StateLevelFact, error) {
	merged := append([]execution.StateLevelFact(nil), stored...)
	byLevel := make(map[uint32]int, len(merged))
	for index, fact := range merged {
		byLevel[fact.LevelID] = index
	}
	for _, fact := range fresh {
		index, known := byLevel[fact.LevelID]
		if !known {
			byLevel[fact.LevelID] = len(merged)
			merged = append(merged, fact)
			continue
		}
		if merged[index].Result != fact.Result || merged[index].DetectFingerprint != fact.DetectFingerprint {
			return nil, &namedEvaluationError{code: "STATE_LEVEL_FACT_DISAGREEMENT",
				err: fmt.Errorf("alarmd evaluation: Level %d disagrees with the stored fact for the same record", fact.LevelID)}
		}
	}
	return merged, nil
}

// namedEvaluationError carries the cause's own bounded name out of the
// evaluation. Without it the name of the failure is decided by which wrap site
// the error reached, so everything thrown from one site aggregates into one
// value and the cause is left in the free-text message - the only field that
// says why, and the only one that is rate limited.
//
// The category is deliberately absent: where the failure happened is what the
// wrapping stage knows, and it stays that stage's answer.
type namedEvaluationError struct {
	code string
	err  error
}

func (e *namedEvaluationError) Error() string { return e.err.Error() }

func (e *namedEvaluationError) Unwrap() error { return e.err }

func (e *namedEvaluationError) QueryFailure() (string, string) { return "", e.code }

// alertDimensions are a record's dimensions as the alert identity reads them:
// the record's own, with the host overlay written over them where there is
// one, as the platform's fuller rewrites a record placed by its host id
// before the alert is built from it. The series' identity and its State
// stay on the record's own dimensions; only the alert reads these.
func alertDimensions(dimensions map[string]json.RawMessage, overlay map[string]json.RawMessage) map[string]json.RawMessage {
	if len(overlay) == 0 {
		return dimensions
	}
	merged := make(map[string]json.RawMessage, len(dimensions)+len(overlay))
	for key, value := range dimensions {
		merged[key] = value
	}
	for key, value := range overlay {
		merged[key] = value
	}
	return merged
}

// noDataEndSource is the trigger's view of the source liveness judge for one
// record: nil without a judge, else the Plan's primary source at the
// record's period.
func (e *Evaluator) noDataEndSource(header execution.InternalExecutionHeader, plan execution.PlanIdentity,
	series execution.SeriesIdentityDigest, judged int64) trigger.NoDataEndSource {
	if e.liveness == nil {
		return nil
	}
	return recordSource{judge: e.liveness, header: header, plan: plan, series: series, judged: judged}
}

type recordSource struct {
	judge  sourceliveness.Judge
	header execution.InternalExecutionHeader
	plan   execution.PlanIdentity
	series execution.SeriesIdentityDigest
	judged int64
}

func (source recordSource) SourceAlive(levelID uint32, spanSeconds, lastRealPoint int64) bool {
	facts, _ := source.header.PrimaryQueryFacts(source.plan)
	verdict := source.judge.Judge(sourceliveness.Subject{Plan: source.plan, LevelID: levelID, Series: source.series,
		NoDataSpanSeconds: spanSeconds, LastRealPoint: lastRealPoint}, facts, source.judged)
	return verdict.Ends()
}

func (source recordSource) DueNext(_ uint32, lastRealPoint, spanSeconds int64) {
	if facts, found := source.header.PrimaryQueryFacts(source.plan); found {
		source.judge.Ahead(facts, lastRealPoint, source.judged, spanSeconds)
	}
}

// withMultiDetectRounds is the rounds a series of an item detected over
// several is judged at: every source time any of its inputs has a point of
// the series at, the PRIMARY's record where it has one and the first other
// input's in requirement order where it has none. A round some input has no
// point at is then judged, and undecided, rather than left a hole: a hole
// settled is a quiet minute toward recovery, an input missing is not. The
// record a round is judged at is only its time and identity - every input's
// threshold reads its own point (detect's MultiDetectThreshold) - and the
// record id is the series' and the time's, whichever input it came from
// (contract.DeriveRecordIDV2). A series no input has is no round at all, as
// a series of one query that does not appear.
func withMultiDetectRounds(input execution.SeriesEvaluationInputRequest, primary []execution.RecordView) ([]execution.RecordView, error) {
	peers := make([]execution.NamedInputBinding, 0, len(input.Inputs))
	for _, binding := range input.Inputs {
		if binding.Role == execution.InputRoleMultiDetectInput && binding.View != nil {
			peers = append(peers, binding)
		}
	}
	if len(peers) == 0 {
		return primary, nil
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].RequirementID < peers[j].RequirementID })
	times := make(map[int64]struct{}, len(primary))
	for _, record := range primary {
		times[record.SourceTime()] = struct{}{}
	}
	rounds := primary
	for _, binding := range peers {
		for index := 0; index < binding.View.Len(); index++ {
			record, ok := binding.View.Record(index)
			if !ok || execution.SeriesIdentityDigest(record.DimensionIdentityDigest()) != input.SeriesIdentity {
				return nil, errors.New("alarmd evaluation: multi-detect input record differs from named-input series")
			}
			if _, judged := times[record.SourceTime()]; judged {
				continue
			}
			times[record.SourceTime()] = struct{}{}
			rounds = append(rounds, record)
		}
	}
	return rounds, nil
}

// provablePartialRound is whether a series of due is evaluated with its
// PRIMARY come back PARTIAL (016 B3b): every Level registered for the
// input's evidence (execution.PartialPrimaryProvable), under a guard its
// proofs stand on (execution.PartialGuardCompatible).
func provablePartialRound(due execution.DuePlan, inputs []execution.SeriesEvaluationInputRequest, gaps execution.GapLoadResult) bool {
	var bindings []execution.NamedInputBinding
	for _, input := range inputs {
		bindings = append(bindings, input.Inputs...)
	}
	return execution.PartialPrimaryProvable(due, bindings) && execution.PartialGuardCompatible(due, gaps)
}

// partialRoundOutcomes are a provable PARTIAL round's outcomes (016 B3b): a
// Level the trigger found ABNORMAL keeps it, with one proof for each PARTIAL
// input affecting it - the points that came back crossed, and those that did
// not could only have crossed more - and every other is UNKNOWN for the
// round's incomplete input, never NORMAL: a point that did not come back may
// have crossed. RECOVERY is held already (holdRecovery).
func partialRoundOutcomes(due execution.DuePlan, bindings []execution.NamedInputBinding, outcomes []execution.LevelOutcome) {
	for i := range outcomes {
		levelID := outcomes[i].LevelID
		switch outcomes[i].Outcome {
		case execution.LevelOutcomeAbnormal:
			outcomes[i].PartialProofs = partialProofsFor(due, bindings, levelID)
		case execution.LevelOutcomeNormal, execution.LevelOutcomeUnknown:
			folded, _ := execution.RoundGuardReasonForLevel(bindings, due.Identity, levelID)
			outcome := outcomes[i]
			outcome.Outcome, outcome.ReasonCode = execution.LevelOutcomeUnknown, folded
			outcome.GuardTail, outcome.ReasonCarried = false, false
			outcome.RecoveryWithheld = 0
			outcomes[i] = outcome.WithReasonOrigin(execution.ReasonOrigin{})
		}
	}
}

// partialProofsFor is a proof for each PARTIAL binding of due affecting
// levelID, closing its evidence with the Level's registered proof.
func partialProofsFor(due execution.DuePlan, bindings []execution.NamedInputBinding, levelID uint32) []execution.PartialDecisionProof {
	var proof *execution.PartialProofRef
	for _, capability := range due.PartialCapabilities {
		if capability.LevelID == levelID {
			proof = capability.Proof
		}
	}
	var proofs []execution.PartialDecisionProof
	for _, binding := range bindings {
		if binding.Consumer.Plan != due.Identity || (binding.Consumer.HasLevel && binding.Consumer.LevelID != levelID) ||
			binding.Completeness != execution.CompletenessPartial || binding.PartialEvidence == nil || proof == nil {
			continue
		}
		proofs = append(proofs, execution.PartialDecisionProof{RequirementID: binding.RequirementID, DatasetName: binding.DatasetName,
			EvidenceDigest: binding.PartialEvidence.EvidenceDigest, Proof: *proof, Result: execution.PartialProofProvenAbnormal})
	}
	return proofs
}

// partialRoundFacts are the facts a provable PARTIAL round writes: an
// UNKNOWN Level's point unavailable for the round's input - the result
// contract takes no NORMAL or ANOMALOUS fact for an UNKNOWN outcome of an
// input not whole (stateFactMayAdvanceUnknown), so a point crossing short of
// its trigger is a hole the next windows do not count (016 B3b, the second
// way) - and an ABNORMAL Level's as detected. holes is the
// Levels whose point crossed and was so written: the delay the second way
// costs, counted.
func partialRoundFacts(facts []detect.LevelFact, outcomes []execution.LevelOutcome) (written []detect.LevelFact, holes uint32) {
	unknown := make(map[uint32]execution.ReasonCode, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Outcome == execution.LevelOutcomeUnknown {
			unknown[outcome.LevelID] = outcome.ReasonCode
		}
	}
	written = make([]detect.LevelFact, len(facts))
	for i, fact := range facts {
		if reason, ok := unknown[fact.Definition.LevelID]; ok {
			if fact.Result == detect.FactResultAnomalous {
				holes++
			}
			fact.Result, fact.ReasonCode = detect.FactResultUnavailable, string(reason)
		}
		written[i] = fact
	}
	return written, holes
}
