// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"log/slog"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/cmdbcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

const (
	// targetTransitionLineInterval is how often one tenant's targets going
	// one way for one reason are written, and maxTargetTransitionNamed how
	// many of the strategies a line names; its count is of all of them.
	targetTransitionLineInterval = 10 * time.Minute
	maxTargetTransitionNamed     = 20
)

// withCMDBTenants adds every tenant's host index, and the dynamic groups kept
// beside it that are not being read, to the CMDB cache's endpoint.
func withCMDBTenants(endpoints func() []fleet.Endpoint, indexes *cmdbcache.TenantStores, groups *cmdbcache.PlatformGroupStores,
	now func() time.Time) func() []fleet.Endpoint {
	return func() []fleet.Endpoint {
		list := endpoints()
		for index := range list {
			if list[index].Role != fleet.EndpointCMDBCache || list[index].Writer == nil {
				continue
			}
			at := now()
			tenants := tenantIndexEvidence(indexes.Healths(), at)
			list[index].Writer.TenantsTotal = len(tenants)
			list[index].Writer.Tenants = tenants[:min(len(tenants), fleet.MaxCMDBTenantEvidence)]
			failing := tenantGroupEvidence(groups.Healths(), at)
			list[index].Writer.ScopeGroups = failing[:min(len(failing), fleet.MaxCMDBTenantEvidence)]
		}
		return list
	}
}

// tenantIndexEvidence is each tenant's index at at, those something needs and
// cannot decide on first, then the others not to be decided on.
func tenantIndexEvidence(healths []cmdbcache.TenantHealth, at time.Time) []fleet.TenantIndexEvidence {
	list := make([]fleet.TenantIndexEvidence, 0, len(healths))
	for _, tenant := range healths {
		health := tenant.Health
		evidence := fleet.TenantIndexEvidence{TenantID: tenant.Tenant, State: cmdbIndexStateWord(health),
			Hosts: health.Hosts, ServiceInstances: health.ServiceInstances}
		if health.Loaded && health.Published {
			age := health.PublishedAge.Seconds()
			evidence.PublishedAgeSeconds = &age
		}
		if !health.DegradedSince.IsZero() {
			age := max(at.Sub(health.DegradedSince), 0).Seconds()
			evidence.UnusableAgeSeconds = &age
		}
		if !health.UnansweredAt.IsZero() {
			age := max(at.Sub(health.UnansweredAt), 0).Seconds()
			evidence.UnansweredAgeSeconds = &age
		}
		list = append(list, evidence)
	}
	rank := func(evidence fleet.TenantIndexEvidence) int {
		switch {
		case evidence.Down():
			return 0
		case evidence.State != metric.CMDBIndexUsable:
			return 1
		}
		return 2
	}
	sort.SliceStable(list, func(i, j int) bool { return rank(list[i]) < rank(list[j]) })
	return list
}

// tenantGroupEvidence is the tenants whose dynamic groups' refreshes fail,
// the longest first.
func tenantGroupEvidence(healths []cmdbcache.TenantGroupHealth, at time.Time) []fleet.TenantGroupEvidence {
	var list []fleet.TenantGroupEvidence
	for _, tenant := range healths {
		if health := tenant.Health; health.RefreshFailed && !health.FailingSince.IsZero() {
			list = append(list, fleet.TenantGroupEvidence{TenantID: tenant.Tenant, Referenced: health.Referenced, Failing: health.Failing,
				FailingSinceAgeSeconds: max(at.Sub(health.FailingSince), 0).Seconds(), FailingReason: health.FailureReason})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].FailingSinceAgeSeconds > list[j].FailingSinceAgeSeconds })
	return list
}

func cmdbIndexStateWord(health cmdbcache.Health) string {
	if health.DegradedReason == "" {
		return metric.CMDBIndexUsable
	}
	return health.DegradedReason
}

// cmdbTenantReadings is every tenant's index as the collector reads it.
func cmdbTenantReadings(healths []cmdbcache.TenantHealth) []metric.CMDBTenantReading {
	readings := make([]metric.CMDBTenantReading, 0, len(healths))
	for _, tenant := range healths {
		readings = append(readings, metric.CMDBTenantReading{Tenant: tenant.Tenant, Degraded: tenant.Health.DegradedReason != ""})
	}
	return readings
}

// targetTransitionLines writes a line when strategies' targets stop being
// answered and when they are again: one per tenant, direction, source and
// reason for everything since the last publish, at once the first time and
// then at most every targetTransitionLineInterval, holding what came between
// for the next. What is held is a target's latest transition: one that came
// back while its going was held is not then written as gone, so the last line
// that names a strategy is where it is. It is called at every publish, so
// what is held is written when due though nothing more happens. Its caller is
// one goroutine.
//
// The resolution's own observation is sampled hourly, a line per strategy:
// that said nothing of when an outage began, and it began for all at once.
func targetTransitionLines(logger *observability.Logger, now func() time.Time) func([]fleet.TargetTransition) {
	if logger == nil {
		return nil
	}
	type key struct{ tenant, to, source, reason string }
	type line struct {
		strategies map[string]struct{}
		since      time.Time
	}
	written := map[key]time.Time{}
	held := map[fleet.TargetRef]fleet.TargetTransition{}
	return func(transitions []fleet.TargetTransition) {
		at := now()
		for _, transition := range transitions {
			held[transition.Target] = transition
		}
		for k, last := range written {
			if at.Sub(last) >= targetTransitionLineInterval {
				delete(written, k)
			}
		}
		lines := map[key]*line{}
		for target, transition := range held {
			k := key{transition.TenantID, transition.To, transition.Source, transition.Reason}
			if _, recent := written[k]; recent {
				continue
			}
			of := lines[k]
			if of == nil {
				of = &line{strategies: map[string]struct{}{}, since: transition.Since}
				lines[k] = of
			}
			of.strategies[target.Strategy.StrategyID] = struct{}{}
			if transition.Since.Before(of.since) {
				of.since = transition.Since
			}
			delete(held, target)
		}
		due := make([]key, 0, len(lines))
		for k := range lines {
			due = append(due, k)
		}
		// In the order they began: an outage before its end.
		sort.Slice(due, func(i, j int) bool {
			left, right := due[i], due[j]
			if (left.to == fleet.TargetBecameUnavailable) != (right.to == fleet.TargetBecameUnavailable) {
				return left.to == fleet.TargetBecameUnavailable
			}
			if left.tenant != right.tenant {
				return left.tenant < right.tenant
			}
			if left.source != right.source {
				return left.source < right.source
			}
			if left.to != right.to {
				return left.to < right.to
			}
			return left.reason < right.reason
		})
		for _, k := range due {
			names := make([]string, 0, len(lines[k].strategies))
			for name := range lines[k].strategies {
				names = append(names, name)
			}
			sort.Strings(names)
			write, result := logger.InfoEvent, observability.ResultSuccess
			if k.to == fleet.TargetBecameUnavailable {
				result = observability.ResultDegraded
				if k.source != fleet.TargetSourceReference {
					write = logger.WarnEvent
				}
			}
			write("target_resolution_transition", result, 0,
				slog.String("bk_tenant_id", k.tenant), slog.String("to", k.to), slog.String("source", k.source),
				slog.String("reason", k.reason), slog.Int("strategies", len(names)),
				slog.Any("strategy_ids", names[:min(len(names), maxTargetTransitionNamed)]),
				slog.Time("since", lines[k].since))
			written[k] = at
		}
	}
}
