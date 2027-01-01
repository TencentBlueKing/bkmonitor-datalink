// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package fleet

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
)

type resolving struct {
	tracker *Tracker
	at      time.Time
}

func newResolving() *resolving {
	r := &resolving{at: time.Unix(1_800_000_000, 0)}
	r.tracker = NewTracker(nil, "r", func() time.Time { return r.at })
	return r
}

func (r *resolving) see(group, strategy string, state targetplan.ResolutionState, selectors ...observability.TargetSelectorFacts) {
	r.tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentAccess,
		Stage: observability.StageTargetResolved, Result: observability.ResultSuccess,
		Trace: observability.TraceFields{QueryGroupKey: group},
		TargetResolution: &observability.TargetResolutionFacts{StrategyID: strategy, TenantID: "t", BusinessID: "2", IntervalSeconds: 60,
			State: string(state), Selectors: selectors}})
}

func failed(kind, reason string, index bool) observability.TargetSelectorFacts {
	return observability.TargetSelectorFacts{Kind: kind, State: string(targetplan.SelectorUnavailable), Reason: reason, FromHostIndex: index}
}

// What a target waits on is read from its selectors: stale is the index's or
// the group's by which of them was judged so, a reference that is gone is
// neither, and a cache down beside a gone reference is the cache.
func TestAnUnresolvedTargetNamesWhatItWaitsOn(t *testing.T) {
	gone := failed(targetplan.SelectorKindGroup, "key_missing", false)
	for name, test := range map[string]struct {
		selectors []observability.TargetSelectorFacts
		source    string
		listed    bool
	}{
		"index empty":          {[]observability.TargetSelectorFacts{failed(targetplan.SelectorKindTopology, targetplan.ReasonIndexUnavailable, true)}, TargetSourceHostIndex, true},
		"index stale":          {[]observability.TargetSelectorFacts{failed(targetplan.SelectorKindGroup, targetplan.ReasonStale, true)}, TargetSourceHostIndex, true},
		"group stale":          {[]observability.TargetSelectorFacts{failed(targetplan.SelectorKindGroup, targetplan.ReasonStale, false)}, TargetSourceDynamicGroups, true},
		"group unread":         {[]observability.TargetSelectorFacts{failed(targetplan.SelectorKindGroup, targetplan.ReasonReadFailed, false)}, TargetSourceDynamicGroups, true},
		"group gone":           {[]observability.TargetSelectorFacts{gone}, TargetSourceReference, false},
		"group gone and empty": {[]observability.TargetSelectorFacts{gone, failed(targetplan.SelectorKindTopology, targetplan.ReasonIndexUnavailable, true)}, TargetSourceHostIndex, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResolving()
			r.see("qg", "7", targetplan.ResolutionUnavailable, test.selectors...)
			taken := r.tracker.TakeTargetTransitions()
			if len(taken) != 1 || taken[0].Source != test.source || taken[0].To != TargetBecameUnavailable {
				t.Fatalf("transitions = %+v, want one waiting on %s", taken, test.source)
			}
			rows, facts := r.tracker.NoData(), r.tracker.TargetsUnresolved()
			if (len(rows) == 1) != test.listed || (len(facts) == 1) != test.listed {
				t.Fatalf("rows %+v facts %+v, want listed %t", rows, facts, test.listed)
			}
			if !test.listed {
				return
			}
			check, under, unclassified := checkOf(rows[0], "")
			blocked := blockedOf(rows[0], "")
			if check != CheckDependencyDown || !under || unclassified || blocked == nil || blocked.Dependency != DependencyCMDBCache ||
				blocked.Stage != StageQuery {
				t.Fatalf("row under %s (%t, %t) blocked %+v, want DEPENDENCY_DOWN on the CMDB cache", check, under, unclassified, blocked)
			}
		})
	}
}

// A strategy is written once going in, however many rounds it stays, and has
// a way out by each road: resolved, its group handed over, and never seen
// again on a group still held.
func TestEveryUnresolvedTargetHasAWayOut(t *testing.T) {
	down := failed(targetplan.SelectorKindTopology, targetplan.ReasonIndexUnavailable, true)
	r := newResolving()
	for round := 0; round < 5; round++ {
		r.see("resolved", "1", targetplan.ResolutionUnavailable, down)
		r.see("moved", "2", targetplan.ResolutionUnavailable, down)
		r.see("dropped", "3", targetplan.ResolutionUnavailable, down)
		r.at = r.at.Add(time.Minute)
	}
	taken := strategiesByDirection(r.tracker.TakeTargetTransitions())
	if len(taken) != 1 || taken[TargetBecameUnavailable] != "1,2,3" {
		t.Fatalf("going in = %+v, want the three strategies once each", taken)
	}
	if again := r.tracker.TakeTargetTransitions(); len(again) != 0 {
		t.Fatalf("taken twice: %+v", again)
	}
	r.see("resolved", "1", targetplan.ResolutionComplete)
	r.tracker.Forget(map[string]struct{}{"resolved": {}, "dropped": {}})
	if out := strategiesByDirection(r.tracker.TakeTargetTransitions()); len(out) != 2 ||
		out[TargetBecameResolved] != "1" || out[TargetNoLongerHeld] != "2" {
		t.Fatalf("going out = %+v, want 1 resolved and 2 no longer held", out)
	}
	r.at = r.at.Add(5 * time.Minute)
	if len(r.tracker.TargetsUnresolved()) != 1 {
		t.Fatal("a strategy late by a few rounds was dropped")
	}
	r.at = r.at.Add(10 * time.Minute)
	if rows := r.tracker.NoData(); len(rows) != 0 {
		t.Fatalf("rows of a Plan gone = %+v", rows)
	}
	if left := r.tracker.TakeTargetTransitions(); len(left) != 1 || left[0].To != TargetNoLongerHeld || left[0].Target.Strategy.StrategyID != "3" {
		t.Fatalf("the Plan gone left as %+v", left)
	}
}

func strategiesByDirection(transitions []TargetTransition) map[string]string {
	names := map[string][]string{}
	for _, transition := range transitions {
		names[transition.To] = append(names[transition.To], transition.Target.Strategy.StrategyID)
	}
	joined := map[string]string{}
	for to, of := range names {
		sort.Strings(of)
		joined[to] = strings.Join(of, ",")
	}
	return joined
}

// A target that went and came back between two takes is taken where it is,
// and only there: taken both ways, whichever was written last would be what a
// reader believes. Its other form, or the same strategy on another Query
// Group, is a target of its own.
func TestATargetIsTakenWhereItLastWent(t *testing.T) {
	down := failed(targetplan.SelectorKindTopology, targetplan.ReasonIndexUnavailable, true)
	r := newResolving()
	r.see("a", "1", targetplan.ResolutionUnavailable, down)
	r.see("a", "1", targetplan.ResolutionComplete)
	r.see("b", "1", targetplan.ResolutionUnavailable, down)
	r.see("c", "2", targetplan.ResolutionUnavailable, down)
	r.see("c", "2", targetplan.ResolutionComplete)
	r.see("c", "2", targetplan.ResolutionUnavailable, down)
	where := map[string]string{}
	for _, transition := range r.tracker.TakeTargetTransitions() {
		if at, twice := where[transition.Target.QueryGroup]; twice {
			t.Errorf("%s was taken %s and %s", transition.Target.QueryGroup, at, transition.To)
		}
		where[transition.Target.QueryGroup] = transition.To
	}
	if len(where) != 3 || where["a"] != TargetBecameResolved || where["b"] != TargetBecameUnavailable || where["c"] != TargetBecameUnavailable {
		t.Fatalf("taken = %v, want a resolved, b and c unavailable", where)
	}
}

// An index is down when something needs it and got no answer since it became
// unusable: not for being empty, not for a question it answered before, not
// for one asked longest ago, and not in the first minutes of a first read.
func TestAnIndexIsDownOnlyWhenSomethingNeededIt(t *testing.T) {
	age := func(value time.Duration) *float64 { seconds := value.Seconds(); return &seconds }
	for name, test := range map[string]struct {
		evidence TenantIndexEvidence
		down     bool
	}{
		"empty, never asked":         {TenantIndexEvidence{State: cmdbIndexEmpty, UnusableAgeSeconds: age(time.Hour)}, false},
		"empty and asked":            {TenantIndexEvidence{State: cmdbIndexEmpty, UnusableAgeSeconds: age(time.Hour), UnansweredAgeSeconds: age(time.Minute)}, true},
		"asked before this outage":   {TenantIndexEvidence{State: cmdbIndexStale, UnusableAgeSeconds: age(time.Minute), UnansweredAgeSeconds: age(time.Hour)}, false},
		"asked by a daily strategy":  {TenantIndexEvidence{State: cmdbIndexStale, UnusableAgeSeconds: age(48 * time.Hour), UnansweredAgeSeconds: age(23 * time.Hour)}, true},
		"nothing asks any more":      {TenantIndexEvidence{State: cmdbIndexStale, UnusableAgeSeconds: age(48 * time.Hour), UnansweredAgeSeconds: age(25 * time.Hour)}, false},
		"first read, a minute in":    {TenantIndexEvidence{State: cmdbIndexNeverLoaded, UnusableAgeSeconds: age(time.Minute), UnansweredAgeSeconds: age(0)}, false},
		"first read, five in":        {TenantIndexEvidence{State: cmdbIndexNeverLoaded, UnusableAgeSeconds: age(5 * time.Minute), UnansweredAgeSeconds: age(0)}, true},
		"usable, with an old demand": {TenantIndexEvidence{State: "usable", UnansweredAgeSeconds: age(0)}, false},
	} {
		if got := test.evidence.Down(); got != test.down {
			t.Errorf("%s: down = %t, want %t", name, got, test.down)
		}
	}
}

// Many tenants down are one standing with ten named and the rest counted, and
// refreshes failing under the bound are none.
func TestTheCMDBStandingsAreBounded(t *testing.T) {
	hour, minute := time.Hour.Seconds(), time.Minute.Seconds()
	tenants := make([]TenantIndexEvidence, 0, 14)
	for index := 0; index < 14; index++ {
		tenants = append(tenants, TenantIndexEvidence{TenantID: fmt.Sprintf("t%02d", index), State: cmdbIndexEmpty,
			UnusableAgeSeconds: &hour, UnansweredAgeSeconds: &minute})
	}
	snapshot := Snapshot{Dependencies: []Endpoint{
		{Role: EndpointCMDBCache, Writer: &WriterEvidence{Tenants: tenants,
			ScopeGroups: []TenantGroupEvidence{{TenantID: "g", FailingSinceAgeSeconds: 60}}}},
		{Role: EndpointTargetGroup, Writer: &WriterEvidence{State: groupsRefreshFailed, FailingSinceAgeSeconds: &minute}},
	}}
	standings := cmdbDegradations("r", snapshot)
	if len(standings) != 1 || standings[0].Kind != DegradationCMDBIndexUnusable ||
		strings.Count(standings[0].Text, "tenant t") != MaxCMDBTenantsNamed || !strings.Contains(standings[0].Text, "and 4 more tenants") {
		t.Fatalf("standings = %+v", standings)
	}
	snapshot.Dependencies[0].Writer.ScopeGroups[0].FailingSinceAgeSeconds = 181
	snapshot.Dependencies[1].Writer.FailingSinceAgeSeconds = &hour
	standings = cmdbDegradations("r", snapshot)
	if len(standings) != 2 || standings[1].Kind != DegradationTargetGroupsUnread || !strings.Contains(standings[1].Text, "tenant g") ||
		standings[1].AgeSeconds == nil || *standings[1].AgeSeconds != hour {
		t.Fatalf("standings = %+v, want both groups' under one", standings)
	}
}
