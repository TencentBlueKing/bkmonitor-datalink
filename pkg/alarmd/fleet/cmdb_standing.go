// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package fleet

import (
	"fmt"
	"strings"
	"time"
)

const (
	// CMDBReadStanding is how long a first read of a tenant's host index has
	// not landed, or the dynamic groups' refreshes have failed, before it is
	// a standing of the replica: three refreshes. One is a moment, and what is
	// held is served past it meanwhile.
	CMDBReadStanding = 3 * time.Minute
	// CMDBAskedWithin is how recently something must have needed an index
	// that cannot be decided on for it to be a dependency down: the longest
	// period a Plan is evaluated at, so a daily strategy counts between its
	// rounds, and an index nothing reads any more does not.
	CMDBAskedWithin = 24 * time.Hour
	// MaxCMDBTenantsNamed is how many tenants a standing names.
	MaxCMDBTenantsNamed = 10
	// MaxCMDBTenantEvidence is how many tenants a replica's evidence lists.
	MaxCMDBTenantEvidence = 100
)

// The host index states that cannot be decided on (cmdbcache.Index*).
const (
	cmdbIndexNeverLoaded = "never_loaded"
	cmdbIndexStale       = "index_stale"
	cmdbIndexEmpty       = "index_empty"
	groupsRefreshFailed  = "refresh_failed"
)

// TenantIndexEvidence is one tenant's host index as a replica holds it.
type TenantIndexEvidence struct {
	TenantID         string `json:"tenant_id"`
	State            string `json:"state"`
	Hosts            int    `json:"hosts"`
	ServiceInstances int    `json:"service_instances"`
	// PublishedAgeSeconds is how long ago the writer published what is held,
	// where the writer says.
	PublishedAgeSeconds *float64 `json:"published_age_seconds,omitempty"`
	// UnusableAgeSeconds is how long the index has not been one to decide
	// on, whichever of the states it went through, and UnansweredAgeSeconds
	// how long ago something last needed it and got no answer. Absent while
	// it is usable, and until something has.
	UnusableAgeSeconds   *float64 `json:"unusable_age_seconds,omitempty"`
	UnansweredAgeSeconds *float64 `json:"unanswered_age_seconds,omitempty"`
}

// TenantGroupEvidence is one tenant's dynamic groups, as the platform keeps
// them beside its host hash, while their refreshes fail.
type TenantGroupEvidence struct {
	TenantID               string  `json:"tenant_id"`
	Referenced             int     `json:"referenced"`
	Failing                int     `json:"failing"`
	FailingSinceAgeSeconds float64 `json:"failing_since_age_seconds"`
	FailingReason          string  `json:"failing_reason"`
}

// Down says the index is one something needs and cannot decide on.
//
// Both halves are asked. An index that is empty and never asked is a tenant
// without hosts; one asked only before it became unusable was answered then.
func (index TenantIndexEvidence) Down() bool {
	switch index.State {
	case cmdbIndexStale, cmdbIndexEmpty:
	case cmdbIndexNeverLoaded:
		if index.UnusableAgeSeconds == nil || *index.UnusableAgeSeconds < CMDBReadStanding.Seconds() {
			return false
		}
	default:
		return false
	}
	return index.UnusableAgeSeconds != nil && index.UnansweredAgeSeconds != nil &&
		*index.UnansweredAgeSeconds <= *index.UnusableAgeSeconds && *index.UnansweredAgeSeconds <= CMDBAskedWithin.Seconds()
}

// writerDown says what the platform writes under a role is not there for
// this deployment to decide on, though its connection answers.
func writerDown(endpoint Endpoint) bool {
	writer := endpoint.Writer
	if writer == nil {
		return false
	}
	for _, index := range writer.Tenants {
		if index.Down() {
			return true
		}
	}
	for _, groups := range writer.ScopeGroups {
		if groups.FailingSinceAgeSeconds >= CMDBReadStanding.Seconds() {
			return true
		}
	}
	return endpoint.Role == EndpointTargetGroup && writer.State == groupsRefreshFailed &&
		writer.FailingSinceAgeSeconds != nil && *writer.FailingSinceAgeSeconds >= CMDBReadStanding.Seconds()
}

// cmdbDegradations are the standings of the CMDB caches a replica decides
// its targets on: a tenant's host index it cannot decide on while something
// needs it, and dynamic groups whose refreshes keep failing. The reads
// themselves succeed in the first, so nothing else in the snapshot says it.
func cmdbDegradations(replica string, snapshot Snapshot) []Degradation {
	var out []Degradation
	if caches := endpointByRole(snapshot.Dependencies, EndpointCMDBCache); caches != nil && caches.Writer != nil {
		var named []string
		down, oldest := 0, 0.0
		for _, index := range caches.Writer.Tenants {
			if !index.Down() {
				continue
			}
			down++
			oldest = max(oldest, *index.UnusableAgeSeconds)
			if len(named) == MaxCMDBTenantsNamed {
				continue
			}
			text := fmt.Sprintf("tenant %s: %s for %s, %d hosts held", index.TenantID, index.State,
				ageWords(*index.UnusableAgeSeconds), index.Hosts)
			if index.PublishedAgeSeconds != nil {
				text += fmt.Sprintf(", last published %s ago", ageWords(*index.PublishedAgeSeconds))
			}
			named = append(named, text+unresolvedWords(snapshot.TargetsUnresolved, TargetSourceHostIndex, index.TenantID)+unmatchedWords)
		}
		if down > 0 {
			text := "the CMDB host cache cannot be decided on: " + strings.Join(named, "; ")
			if more := down - len(named); more > 0 {
				text += fmt.Sprintf("; and %d more tenants", more)
			}
			out = append(out, Degradation{Kind: DegradationCMDBIndexUnusable, Replica: replica, Stage: "cmdb_cache",
				Text: text, AgeSeconds: &oldest})
		}
	}
	var failing []string
	oldest := 0.0
	if groups := endpointByRole(snapshot.Dependencies, EndpointTargetGroup); groups != nil && writerDown(*groups) {
		oldest = *groups.Writer.FailingSinceAgeSeconds
		failing = append(failing, fmt.Sprintf("the target group cache for %s (%s), %d groups held",
			ageWords(oldest), groups.Writer.FailingReason, groups.Writer.Count))
	}
	if caches := endpointByRole(snapshot.Dependencies, EndpointCMDBCache); caches != nil && caches.Writer != nil {
		more := 0
		for _, groups := range caches.Writer.ScopeGroups {
			if groups.FailingSinceAgeSeconds < CMDBReadStanding.Seconds() {
				continue
			}
			oldest = max(oldest, groups.FailingSinceAgeSeconds)
			if len(failing) >= MaxCMDBTenantsNamed {
				more++
				continue
			}
			failing = append(failing, fmt.Sprintf("the platform's dynamic groups of tenant %s for %s (%s), %d of %d groups",
				groups.TenantID, ageWords(groups.FailingSinceAgeSeconds), groups.FailingReason, groups.Failing, groups.Referenced))
		}
		if more > 0 {
			failing = append(failing, fmt.Sprintf("and %d more tenants", more))
		}
	}
	if len(failing) > 0 {
		out = append(out, Degradation{Kind: DegradationTargetGroupsUnread, Replica: replica, Stage: "target_group", AgeSeconds: &oldest,
			Text: "refreshes fail: " + strings.Join(failing, "; ") + unresolvedWords(snapshot.TargetsUnresolved, TargetSourceDynamicGroups, "")})
	}
	return out
}

// unmatchedWords is what an index that cannot be decided on does to the
// strategies that do not wait on it: a target that is the item's own field
// is held to no record that names a host, nor is the host's status (admission
// keeps the alert and counts the fact as unavailable), so they go on
// detecting over hosts their target leaves out. A strategy with a target plan
// is the one that waits.
const unmatchedWords = "; a record that names a host is let in without being matched against its strategy's own target or the host's status"

// unresolvedWords is how many strategies' target plans wait on source, of
// tenant or of every one, with some of their names.
func unresolvedWords(facts []TargetUnresolvedFacts, source, tenant string) string {
	count, named := 0, []string{}
	for _, unresolved := range facts {
		if unresolved.Source == source && (tenant == "" || unresolved.TenantID == tenant) {
			count += unresolved.Strategies
			named = append(named, unresolved.Named...)
		}
	}
	if count == 0 {
		return ", no target plan unresolved for it"
	}
	named = named[:min(len(named), MaxTargetUnresolvedNamed)]
	text := fmt.Sprintf(", %d strategies' target plans unresolved for it: %s", count, strings.Join(named, ", "))
	if more := count - len(named); more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

func ageWords(seconds float64) string {
	return (time.Duration(seconds) * time.Second).String()
}
