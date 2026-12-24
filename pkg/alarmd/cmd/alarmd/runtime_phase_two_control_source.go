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
	"slices"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// controlSourceState is what this process knows about the control plane's
// strategy source refresh, kept as state rather than as transitions. The
// bundle already reported the transition into the degraded state, once; a
// deployment whose source failed every round for three releases produced
// exactly one such report per release and read as healthy in between. The
// facts here are read at scrape and at publish, from the state as it is.
//
// Guarded by the bundle's mutex.
type controlSourceState struct {
	// role is the process's part in the refresh as of the last acquisition
	// attempt; unacquiredSince is when it last became unacquired, zero in
	// any other role.
	role            observability.ControlSourceRole
	unacquiredSince time.Time
	// known is set by the first control result this process applied, so
	// that before it there is no mode to report rather than a made-up one.
	known bool
	// degradedSince is when the current degraded episode of this process
	// began; zero while healthy. This process only: a restart resets it,
	// which is why the verdict reads it only where no persisted success
	// exists to read instead.
	degradedSince time.Time
	// lastFailureExit and lastFailure describe the last failed round: where
	// it stopped and what it said, bounded. They are the copy of the log
	// line that does not scroll away, cleared when a round succeeds.
	lastFailureExit string
	lastFailure     string
	// set is the account of the source's active set across this process's
	// rounds -- which strategies it dropped, since when, and whether they
	// came back -- what one round's composition cannot say. Nil until the
	// first composition, so a follower publishes no account of its own.
	set *fleet.SourceSetLedger
	// splits is each realtime Query Group's last split this process made
	// as the Leader, for the fleet.
	splits fleet.RealtimePieceSplitLedger
	// saltModes is how the last successful publication split each realtime Query Group by salt or by series hash,
	// and saltModesOmitted how many past the bound it did not list.
	saltModes        []fleet.RealtimeSaltModeFacts
	saltModesOmitted int
	// saltSwitchovers is what the Leader's last read of the tables' salt switchovers named, as the source facts list it.
	saltSwitchovers fleet.SourceFacts
	// composition is what the Catalog this process last saw built is made
	// of. Kept from the last round that built one: a degraded round and an
	// activation load compose nothing, and reporting empty then would read
	// as "no data source has any Query Group", which is a different and
	// much more alarming statement than "nothing new was built".
	composition *controlplane.CatalogComposition
	// source is the composition above as the fleet reads it, built at the
	// same moment so the two cannot describe different rounds.
	source *fleet.SourceFacts
	// persistedSuccessAt is the last successful read of the persisted time
	// of the last successful refresh round, by any process; zero when none
	// is known. Read on every refresh tick by every replica, so the age it
	// yields is the same fact everywhere and survives every process.
	persistedSuccessAt time.Time
}

// controlSourceFailureTextLimit bounds the failure text the state keeps: it
// travels on every fleet snapshot, and the cause can quote the store.
const controlSourceFailureTextLimit = 256

// noteControlRole records the outcome of an acquisition attempt: acquired
// means leader; refused without error means another process holds the
// lease; an error means the process could not find out either way.
func (bundle *phaseTwoWorkerBundle) noteControlRole(acquired bool, err error) {
	role := observability.ControlSourceRoleUnacquired
	switch {
	case acquired:
		role = observability.ControlSourceRoleLeader
	case err == nil:
		role = observability.ControlSourceRoleFollower
	}
	bundle.mu.Lock()
	bundle.setControlRoleLocked(role)
	bundle.mu.Unlock()
}

func (bundle *phaseTwoWorkerBundle) setControlRoleLocked(role observability.ControlSourceRole) {
	state := &bundle.controlSource
	if role == observability.ControlSourceRoleUnacquired {
		if state.role != observability.ControlSourceRoleUnacquired || state.unacquiredSince.IsZero() {
			state.unacquiredSince = bundle.dependencies.Now()
		}
	} else {
		state.unacquiredSince = time.Time{}
	}
	state.role = role
}

// noteControlRoundLocked records the state a control result leaves this
// process in. Called under the bundle's mutex by whoever applies the result.
func (bundle *phaseTwoWorkerBundle) noteControlRoundLocked(result phaseTwoControlRefreshResult) {
	state := &bundle.controlSource
	state.known = true
	switch result.Status {
	case phaseTwoControlDegradedLastGood:
		if state.degradedSince.IsZero() {
			state.degradedSince = bundle.dependencies.Now()
		}
		state.lastFailureExit = string(controlplane.SourceRefreshExitOf(result.Cause))
		state.lastFailure = ""
		if result.Cause != nil {
			text := observability.SanitizeErrorText(result.Cause.Error())
			if len(text) > controlSourceFailureTextLimit {
				text = text[:controlSourceFailureTextLimit] + "..."
			}
			state.lastFailure = text
		}
	case phaseTwoControlHealthy:
		state.degradedSince = time.Time{}
		state.lastFailureExit = ""
		state.lastFailure = ""
	}
	state.splits.Note(pieceSplitFactsOf(result.PieceSplits, bundle.dependencies.Now()))
	if result.Published {
		state.saltModes, state.saltModesOmitted = saltModeFactsOf(result.SaltModes)
	}
	if result.SaltSwitchovers != nil {
		state.saltSwitchovers = saltSwitchoverFactsOf(*result.SaltSwitchovers)
	}
	if result.Composition != nil {
		state.composition = result.Composition
		at := bundle.dependencies.Now()
		if state.set == nil {
			state.set = fleet.NewSourceSetLedger(bundle.dependencies.Now)
		}
		if returned := state.set.NoteRound(sourceSetRoundOf(result.Composition, at)); returned > 0 {
			bundle.dependencies.Recorder.AddStrategiesReturnedAfterRemoval(returned)
		}
		state.source = sourceFactsOf(result, at)
		state.source.Set = state.set.Facts(at)
		state.source.PieceSplits = state.splits.Facts()
		state.source.SaltModes, state.source.SaltModesOmitted = state.saltModes, state.saltModesOmitted
		state.source.SaltSwitchoversOpenLong = state.saltSwitchovers.SaltSwitchoversOpenLong
		state.source.SaltSwitchoversOpenLongOmitted = state.saltSwitchovers.SaltSwitchoversOpenLongOmitted
		state.source.SaltSwitchoversMalformed = state.saltSwitchovers.SaltSwitchoversMalformed
		state.source.SaltSwitchoversMalformedOmitted = state.saltSwitchovers.SaltSwitchoversMalformedOmitted
		state.source.SaltSwitchoversReadAt = state.saltSwitchovers.SaltSwitchoversReadAt
		state.source.SaltSwitchoversLastRead = state.saltSwitchovers.SaltSwitchoversLastRead
	}
	bundle.noteActivationLocked(result.Activation)
}

// readPersistedSourceSuccess refreshes the process's copy of the persisted
// success time. A read that fails leaves the previous copy standing: the
// age then reads older than it is, never younger.
func (bundle *phaseTwoWorkerBundle) readPersistedSourceSuccess(ctx context.Context) {
	if bundle == nil || bundle.dependencies.Control == nil || ctx.Err() != nil {
		return
	}
	at, known, err := bundle.dependencies.Control.SourceRefreshSuccessAt(ctx)
	if err != nil || !known {
		return
	}
	bundle.mu.Lock()
	bundle.controlSource.persistedSuccessAt = at
	bundle.mu.Unlock()
}

// controlSourceView is the state read out at one moment, for the metric
// collector and the fleet snapshot to render.
type controlSourceView struct {
	known           bool
	role            observability.ControlSourceRole
	mode            observability.ControlSourceMode
	lastSuccessAt   time.Time
	degradedSince   time.Time
	unacquiredSince time.Time
	lastFailureExit string
	lastFailure     string
	now             time.Time
}

func (bundle *phaseTwoWorkerBundle) controlSourceView() controlSourceView {
	bundle.mu.RLock()
	state := bundle.controlSource
	degraded := bundle.controlDegraded
	bundle.mu.RUnlock()
	view := controlSourceView{
		known: state.known, role: state.role, lastSuccessAt: state.persistedSuccessAt,
		degradedSince: state.degradedSince, unacquiredSince: state.unacquiredSince,
		lastFailureExit: state.lastFailureExit, lastFailure: state.lastFailure,
		now: bundle.dependencies.Now(),
	}
	if view.role == "" {
		view.role = observability.ControlSourceRoleUnacquired
	}
	// Whether a good catalog ever came from a successful refresh is the
	// persisted fact alone. This process having applied a healthy control
	// result says nothing about it: a follower's activation read and a
	// leader's initial read both succeed on the last good publication with
	// no refresh having succeeded, which is exactly the deployment this
	// mode has to name, and on a rolling restart every new pod starts as
	// that follower before it becomes the leader whose rounds fail.
	switch {
	case !degraded:
		view.mode = observability.ControlSourceModeHealthy
	case !state.persistedSuccessAt.IsZero():
		view.mode = observability.ControlSourceModeDegradedLastGood
	default:
		view.mode = observability.ControlSourceModeNeverSucceeded
	}
	return view
}

// staleBeyondBound is the verdict's one reading: no success for longer
// than the design accepts. From the persisted success where there is one;
// where there never was one, from how long this process has been failing,
// because a source broken from the first minute has nothing else to be
// measured by and is the case that most needs measuring.
func (view controlSourceView) staleBeyondBound() bool {
	switch {
	case !view.lastSuccessAt.IsZero():
		return view.now.Sub(view.lastSuccessAt) > controlplane.SourceStalenessBound
	case view.mode == observability.ControlSourceModeNeverSucceeded && !view.degradedSince.IsZero():
		return view.now.Sub(view.degradedSince) > controlplane.SourceStalenessBound
	default:
		return false
	}
}

func (view controlSourceView) leaderAbsentBeyondBound() bool {
	return view.role == observability.ControlSourceRoleUnacquired && !view.unacquiredSince.IsZero() &&
		view.now.Sub(view.unacquiredSince) > controlplane.SourceStalenessBound
}

// controlSourceStats is what the metric collector scrapes.
func (bundle *phaseTwoWorkerBundle) controlSourceStats() metric.ControlSourceStats {
	view := bundle.controlSourceView()
	return metric.ControlSourceStats{Known: view.known, Role: view.role, Mode: view.mode, LastSuccessAt: view.lastSuccessAt}
}

// catalogComposition is the last Catalog composition this process built, for
// the collector to render. Nil on any process that is not the leader now:
// only the leader refreshes, so only the leader answers this, and the
// collector emits nothing rather than zeros that would read as an empty
// Catalog. A former leader keeps the composition it built but stops
// reporting it, or two replicas would each export a Catalog and the older
// one would never move again.
func (bundle *phaseTwoWorkerBundle) catalogComposition() *controlplane.CatalogComposition {
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	if bundle.controlSource.role != observability.ControlSourceRoleLeader {
		return nil
	}
	return bundle.controlSource.composition
}

// controlSourceFleetFacts is what the fleet snapshot publishes. The ages
// are absent, not zero, where unknown: a zero would read as just now.
// sourceFactsOf is the round's composition in the fleet's terms: the
// partition by disposition and every withheld and noted record, with the source's
// change marker beside them.
func sourceFactsOf(result phaseTwoControlRefreshResult, at time.Time) *fleet.SourceFacts {
	composition := result.Composition
	objects := make(map[string]int, len(composition.Objects))
	for disposition, count := range composition.Objects {
		objects[string(disposition)] = count
	}
	// The noted records go with the withheld ones: the fleet files them under
	// its notes, and a noted reason has a capability class like any other.
	records := append(append([]controlplane.ObjectDisposition(nil), composition.WithheldObjects...), composition.NotedObjects...)
	withheld := make([]fleet.WithheldObject, 0, len(records))
	capability := make([]fleet.CapabilityRecord, 0, len(records))
	for _, object := range records {
		withheld = append(withheld, fleet.WithheldObject{StrategyID: object.SourceID, Scope: object.Scope,
			LevelID: object.LevelID, Disposition: string(object.Disposition), Reason: object.Reason, FieldPath: object.FieldPath})
		capability = append(capability, fleet.CapabilityRecord{StrategyID: object.SourceID, Disposition: string(object.Disposition),
			Reason: object.Reason, Scope: object.Scope})
	}
	facts := fleet.NewSourceFacts(at, objects, withheld)
	// Distinct strategies, not records: a strategy has one record per level
	// or Plan, and Listed counts records.
	facts.Capability = fleet.CountCapability(capability, len(composition.ListedStrategies))
	facts.Plans, facts.RevisionedPlans, facts.PlansKnown = composition.PlansTotal, composition.RevisionedPlans, true
	facts.StandardPlans = composition.PlansByWireFormat[contract.WireFormatStandardRawEvent]
	facts.ChangeSignalPresent = result.ChangeSignalPresent
	if result.ChangeSignalPresent {
		age := result.ChangeSignalAgeSeconds
		facts.ChangeSignalAgeSeconds = &age
	}
	return facts
}

// sourceSetRoundOf is the composition's word on the active set for the
// ledger: the strategies the source listed, and the ones the grace cycle
// holds or has removed, by their dispositions.
//
// The two sides are disjoint by construction: the catalog gives
// PENDING_REMOVAL and REMOVED only to a strategy the round did not observe
// in the source (catalog.go, the grace loop starts with "observed ->
// continue"), and every observed strategy gets its own disposition and so
// lands in Listed. The ledger relies on that: it clears an absence on Listed
// after it records one on PendingRemoval, and a strategy on both sides would
// have its grace quietly erased -- the page then says a strategy about to be
// dropped is fine. Anyone changing that loop changes this too.
func sourceSetRoundOf(composition *controlplane.CatalogComposition, at time.Time) fleet.SourceSetRound {
	round := fleet.SourceSetRound{At: at, Listed: composition.ListedStrategies}
	for _, object := range composition.WithheldObjects {
		absent := fleet.AbsentStrategy{StrategyID: object.SourceID}
		if object.AbsentSince > 0 {
			// The catalog's own word on when the strategy was first found
			// absent: the true start, kept on the published audit across
			// leader restarts, where this process's first sight is only a
			// lower bound.
			absent.AbsentSince = time.Unix(object.AbsentSince, 0).UTC()
		}
		switch object.Disposition {
		case controlplane.DispositionPendingRemoval:
			round.PendingRemoval = append(round.PendingRemoval, absent)
		case controlplane.DispositionRemoved:
			round.Removed = append(round.Removed, absent)
		}
	}
	return round
}

// pieceSplitFactsOf is a round's splits as the fleet keeps them, made at at.
// saltSwitchoverFactsOf is what a read of the tables' salt switchovers named as the source facts list it: the
// switchovers open past an hour and the fields refused, each at most fleet.MaxSaltSwitchoverTables, with how many past
// it are not listed, none of either nil; when the read they come from was, and what the latest read came to.
func saltSwitchoverFactsOf(health saltswitch.Health) fleet.SourceFacts {
	var facts fleet.SourceFacts
	listed := health.OpenLong[:min(len(health.OpenLong), fleet.MaxSaltSwitchoverTables)]
	for _, open := range listed {
		facts.SaltSwitchoversOpenLong = append(facts.SaltSwitchoversOpenLong,
			fleet.SaltSwitchoverOpenFacts{Table: open.Table, Kind: open.Kind, From: open.From})
	}
	facts.SaltSwitchoversOpenLongOmitted = len(health.OpenLong) - len(listed)
	refused := health.Malformed[:min(len(health.Malformed), fleet.MaxSaltSwitchoverTables)]
	if len(refused) > 0 {
		facts.SaltSwitchoversMalformed = slices.Clone(refused)
	}
	facts.SaltSwitchoversMalformedOmitted = len(health.Malformed) - len(refused)
	if !health.ReadAt.IsZero() {
		at := health.ReadAt.UTC()
		facts.SaltSwitchoversReadAt = &at
	}
	facts.SaltSwitchoversLastRead = health.LastRead
	return facts
}

// saltModeFactsOf is the publication's salt modes as the page lists them, at most fleet.MaxRealtimeSaltModes, and how
// many past it are not listed.
func saltModeFactsOf(modes []controlplane.RealtimeSaltMode) ([]fleet.RealtimeSaltModeFacts, int) {
	listed := modes[:min(len(modes), fleet.MaxRealtimeSaltModes)]
	facts := make([]fleet.RealtimeSaltModeFacts, 0, len(listed))
	for _, mode := range listed {
		facts = append(facts, fleet.RealtimeSaltModeFacts{QueryGroup: string(mode.QueryGroup), Table: mode.Table,
			Cluster: mode.Cluster, Topic: mode.Topic, Partitions: mode.Partitions, Pieces: mode.Pieces, Reason: mode.Reason})
	}
	return facts, len(modes) - len(listed)
}

func pieceSplitFactsOf(splits []controlplane.RealtimePieceSplit, at time.Time) []fleet.RealtimePieceSplitFacts {
	facts := make([]fleet.RealtimePieceSplitFacts, 0, len(splits))
	for _, split := range splits {
		facts = append(facts, fleet.RealtimePieceSplitFacts{QueryGroup: string(split.QueryGroup), From: split.From, To: split.To,
			Reason: split.Reason, At: at.UTC()})
	}
	return facts
}

// sourceFleetFacts is what the fleet publishes about the source: the last
// round this process composed, or nothing on a process that never led.
func (bundle *phaseTwoWorkerBundle) sourceFleetFacts() *fleet.SourceFacts {
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	return bundle.controlSource.source
}

func (bundle *phaseTwoWorkerBundle) controlSourceFleetFacts() *fleet.ControlSourceFacts {
	view := bundle.controlSourceView()
	if !view.known {
		return nil
	}
	facts := &fleet.ControlSourceFacts{
		Role: string(view.role), Mode: string(view.mode),
		StaleBeyondBound: view.staleBeyondBound(), LeaderAbsentBeyondBound: view.leaderAbsentBeyondBound(),
		LastFailureExit: view.lastFailureExit, LastFailure: view.lastFailure,
	}
	if !view.lastSuccessAt.IsZero() {
		age := view.now.Sub(view.lastSuccessAt).Seconds()
		facts.LastSuccessAgeSeconds = &age
	}
	if !view.degradedSince.IsZero() {
		degraded := view.now.Sub(view.degradedSince).Seconds()
		facts.DegradedSecondsThisProcess = &degraded
	}
	return facts
}
