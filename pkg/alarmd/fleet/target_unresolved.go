// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package fleet

import (
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
)

// KindTargetUnresolved: a strategy whose target the CMDB caches could not
// answer at its latest round. What did not resolve admits no series, so the
// round completes with nothing found and reads as a quiet one: a deployment
// ran six days that way, its host cache empty and every line green.
const KindTargetUnresolved = "TARGET_UNRESOLVED"

// What a target that did not resolve was waiting on, closed.
const (
	// TargetSourceHostIndex: the CMDB host cache - never read, past its
	// bound, or empty.
	TargetSourceHostIndex = "host_index"
	// TargetSourceDynamicGroups: the dynamic groups' cache not read, or past
	// its bound.
	TargetSourceDynamicGroups = "dynamic_groups"
	// TargetSourceReference: the caches answered and what the strategy names
	// is not usable in them - a group gone or malformed, members that place
	// at no host. Not a dependency down: on the transition lines, under no
	// line of the page.
	TargetSourceReference = "reference"
)

// The directions of a target transition, closed.
const (
	TargetBecameUnavailable = "unavailable"
	TargetBecameResolved    = "resolved"
	// TargetNoLongerHeld: the strategy left this replica, or was not seen
	// again within two of its periods, while its target was unresolved.
	TargetNoLongerHeld = "no_longer_held"
)

const (
	// MaxTargetUnresolvedNamed is how many strategies an account of
	// unresolved targets names; its count is of all of them.
	MaxTargetUnresolvedNamed = 10
	// MaxTargetUnresolvedFacts bounds the accounts a snapshot carries, one
	// per source and tenant, those with the most strategies first.
	MaxTargetUnresolvedFacts = 20
	// targetUnresolvedGrace is added to two periods before an account not
	// observed again is taken as the Plan's having gone.
	targetUnresolvedGrace = 10 * time.Minute
)

// TargetUnresolved is a TARGET_UNRESOLVED row's evidence.
type TargetUnresolved struct {
	Strategy StrategyRef `json:"strategy"`
	TenantID string      `json:"tenant_id"`
	// Source is what it waits on (TargetSource*), Selector and Reason the
	// selector that says so and the resolver's word.
	Source   string `json:"source"`
	Selector string `json:"selector"`
	Reason   string `json:"reason"`
	// Since is the first round this process saw it unresolved, ObservedAt
	// the latest.
	Since           time.Time `json:"since"`
	ObservedAt      time.Time `json:"observed_at"`
	IntervalSeconds int64     `json:"interval_seconds,omitempty"`
}

// TargetUnresolvedFacts is a replica's unresolved targets of one tenant
// waiting on one source: how many strategies, some of them by name, and the
// earliest since. It rides in the summary's head.
type TargetUnresolvedFacts struct {
	Source     string    `json:"source"`
	TenantID   string    `json:"tenant_id"`
	Strategies int       `json:"strategies"`
	Named      []string  `json:"named"`
	Since      time.Time `json:"since"`
}

// TargetTransition is one target going one way, for one reason.
type TargetTransition struct {
	Target                       TargetRef
	TenantID, To, Source, Reason string
	// Since is when it went unresolved: on the way in and on the way out.
	Since time.Time
}

// TargetRef is one Plan's target on one Query Group. A transition of it
// supersedes one before it that was not written yet: what is written last of
// a target is where it is.
type TargetRef struct {
	QueryGroup  string
	Strategy    StrategyRef
	ScopeGroups bool
}

// targetPlanKey is one Plan's target in one of its two forms: a target plan's
// selectors, or the dynamic groups a target scope names.
type targetPlanKey struct {
	strategy    StrategyRef
	scopeGroups bool
}

// unresolvedSelector is the selector that says why a target did not resolve,
// a dependency's before a reference's: a strategy that names a deleted group
// and a node of an empty host cache is waiting on the cache.
func unresolvedSelector(facts *observability.TargetResolutionFacts) (source string, selector observability.TargetSelectorFacts) {
	rank := map[string]int{TargetSourceHostIndex: 3, TargetSourceDynamicGroups: 2, TargetSourceReference: 1}
	for _, candidate := range facts.Selectors {
		if candidate.State != string(targetplan.SelectorUnavailable) {
			continue
		}
		if of := targetSourceOf(candidate); rank[of] > rank[source] {
			source, selector = of, candidate
		}
	}
	if source == "" {
		source = TargetSourceReference
	}
	return source, selector
}

func targetSourceOf(selector observability.TargetSelectorFacts) string {
	switch {
	case selector.FromHostIndex, selector.Reason == targetplan.ReasonIndexUnavailable:
		return TargetSourceHostIndex
	case selector.Reason == targetplan.ReasonStale, selector.Reason == targetplan.ReasonReadFailed:
		return TargetSourceDynamicGroups
	}
	return TargetSourceReference
}

// noteTargetResolution keeps the Plans whose targets did not resolve, and
// each going in and out. Called with the lock held.
func (tracker *Tracker) noteTargetResolution(queryGroup string, facts *observability.TargetResolutionFacts) {
	if facts == nil || facts.StrategyID == "" {
		return
	}
	key := targetPlanKey{strategy: StrategyRef{StrategyID: facts.StrategyID, BusinessID: facts.BusinessID}, scopeGroups: facts.ScopeGroups}
	state := tracker.groups[queryGroup]
	var held TargetUnresolved
	var was bool
	if state != nil {
		held, was = state.targetsUnresolved[key]
	}
	if facts.State != string(targetplan.ResolutionUnavailable) {
		if was {
			delete(state.targetsUnresolved, key)
			tracker.noteTargetTransition(queryGroup, key, TargetBecameResolved, held)
		}
		return
	}
	if state == nil {
		if len(tracker.groups) >= tracker.maxTracked {
			tracker.noteDropped(TrackerDroppedObservation, queryGroup)
			return
		}
		state = &queryGroupState{strategies: map[StrategyRef]struct{}{}}
		tracker.groups[queryGroup] = state
	}
	if state.targetsUnresolved == nil {
		state.targetsUnresolved = map[targetPlanKey]TargetUnresolved{}
	}
	now := tracker.now()
	source, selector := unresolvedSelector(facts)
	next := TargetUnresolved{Strategy: key.strategy, TenantID: facts.TenantID, Source: source, Selector: selector.Kind,
		Reason: selector.Reason, Since: now, ObservedAt: now, IntervalSeconds: facts.IntervalSeconds}
	if was {
		next.Since = held.Since
	}
	state.targetsUnresolved[key] = next
	if !was || held.Source != next.Source || held.Reason != next.Reason {
		// Another reason is another line: a cache that came back to a group
		// that is gone is not the outage going on.
		tracker.noteTargetTransition(queryGroup, key, TargetBecameUnavailable, next)
	}
}

// noteTargetTransition keeps the latest transition of one Plan's target until
// it is taken: a cache that went and came back between two takes left the
// target where the latest says, and the one before it would say otherwise.
// Called with the lock held.
func (tracker *Tracker) noteTargetTransition(queryGroup string, key targetPlanKey, to string, target TargetUnresolved) {
	if tracker.targetTransitions == nil {
		tracker.targetTransitions = map[TargetRef]TargetTransition{}
	}
	ref := TargetRef{QueryGroup: queryGroup, Strategy: key.strategy, ScopeGroups: key.scopeGroups}
	tracker.targetTransitions[ref] = TargetTransition{Target: ref, TenantID: target.TenantID, To: to,
		Source: target.Source, Reason: target.Reason, Since: target.Since}
}

// TakeTargetTransitions is the latest transition of every target that had one
// since it was last called, in no order, and forgets them.
func (tracker *Tracker) TakeTargetTransitions() []TargetTransition {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.dropUnseenTargets()
	taken := make([]TargetTransition, 0, len(tracker.targetTransitions))
	for _, transition := range tracker.targetTransitions {
		taken = append(taken, transition)
	}
	tracker.targetTransitions = nil
	return taken
}

// forgetTargets says the targets of a group leaving the table are no longer
// held here. Called with the lock held.
func (tracker *Tracker) forgetTargets(queryGroup string, state *queryGroupState) {
	for key, target := range state.targetsUnresolved {
		tracker.noteTargetTransition(queryGroup, key, TargetNoLongerHeld, target)
	}
}

// dropUnseenTargets drops the accounts of Plans not seen for two of their
// periods: a Plan edited or deleted off a group this replica still holds is
// never observed again, and the tracker is not told. Called with the lock held.
func (tracker *Tracker) dropUnseenTargets() {
	now := tracker.now()
	for queryGroup, state := range tracker.groups {
		for key, target := range state.targetsUnresolved {
			if now.Sub(target.ObservedAt) > 2*time.Duration(target.IntervalSeconds)*time.Second+targetUnresolvedGrace {
				delete(state.targetsUnresolved, key)
				tracker.noteTargetTransition(queryGroup, key, TargetNoLongerHeld, target)
			}
		}
	}
}

// TargetsUnresolved is this replica's unresolved targets that wait on a CMDB
// cache, by source and tenant.
func (tracker *Tracker) TargetsUnresolved() []TargetUnresolvedFacts {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.dropUnseenTargets()
	type key struct{ source, tenant string }
	strategies := map[key]map[string]struct{}{}
	since := map[key]time.Time{}
	for _, state := range tracker.groups {
		for _, target := range state.targetsUnresolved {
			if target.Source == TargetSourceReference {
				continue
			}
			of := key{target.Source, target.TenantID}
			if strategies[of] == nil {
				strategies[of], since[of] = map[string]struct{}{}, target.Since
			}
			strategies[of][target.Strategy.StrategyID] = struct{}{}
			if target.Since.Before(since[of]) {
				since[of] = target.Since
			}
		}
	}
	facts := make([]TargetUnresolvedFacts, 0, len(strategies))
	for of, names := range strategies {
		named := make([]string, 0, len(names))
		for name := range names {
			named = append(named, name)
		}
		sort.Strings(named)
		facts = append(facts, TargetUnresolvedFacts{Source: of.source, TenantID: of.tenant, Strategies: len(names),
			Named: named[:min(len(named), MaxTargetUnresolvedNamed)], Since: since[of]})
	}
	sort.Slice(facts, func(i, j int) bool {
		if facts[i].Strategies != facts[j].Strategies {
			return facts[i].Strategies > facts[j].Strategies
		}
		if facts[i].Source != facts[j].Source {
			return facts[i].Source < facts[j].Source
		}
		return facts[i].TenantID < facts[j].TenantID
	})
	return facts[:min(len(facts), MaxTargetUnresolvedFacts)]
}

// everyTargetUnresolved says every strategy of the object has a target that
// waits on a CMDB cache. Called with the lock held.
func (state *queryGroupState) everyTargetUnresolved() bool {
	waiting := map[StrategyRef]struct{}{}
	for key, target := range state.targetsUnresolved {
		if target.Source != TargetSourceReference {
			waiting[key.strategy] = struct{}{}
		}
	}
	for strategy := range state.strategies {
		if _, waits := waiting[strategy]; !waits {
			return false
		}
	}
	return len(waiting) > 0
}

// targetUnresolvedAnomalies is a TARGET_UNRESOLVED row per strategy of an
// object whose target waits on a CMDB cache. Called with the lock held.
func (tracker *Tracker) targetUnresolvedAnomalies() []Anomaly {
	tracker.dropUnseenTargets()
	var anomalies []Anomaly
	for queryGroup, state := range tracker.groups {
		rows := map[StrategyRef]TargetUnresolved{}
		for key, target := range state.targetsUnresolved {
			if target.Source == TargetSourceReference {
				continue
			}
			// The two forms of one strategy's target are one row, the longer's.
			if held, listed := rows[key.strategy]; !listed || target.Since.Before(held.Since) ||
				target.Since.Equal(held.Since) && !key.scopeGroups {
				rows[key.strategy] = target
			}
		}
		for strategy, target := range rows {
			target := target
			anomalies = append(anomalies, Anomaly{QueryGroup: queryGroup, Kind: KindTargetUnresolved,
				ReasonCode: contract.ReasonTargetResolutionUnavailable, Since: target.Since, SinceFrom: SinceSnapshotContinuity,
				Replica: tracker.replica, Strategies: []StrategyRef{strategy}, TargetUnresolved: &target})
		}
	}
	sort.Slice(anomalies, func(left, right int) bool {
		if anomalies[left].QueryGroup != anomalies[right].QueryGroup {
			return anomalies[left].QueryGroup < anomalies[right].QueryGroup
		}
		return anomalies[left].Strategies[0].StrategyID < anomalies[right].Strategies[0].StrategyID
	})
	return anomalies
}
