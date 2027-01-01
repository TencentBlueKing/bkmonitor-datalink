// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/cmdbcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// linesOf is the lines written so far that name event.
func (buffer *lockedBuffer) linesOf(event string) []string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	var lines []string
	for _, line := range strings.Split(buffer.out.String(), "\n") {
		if strings.Contains(line, `"`+event+`"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

// publishedHealth publishes the fixture's fleet snapshot and reads the health
// route, as an operator does.
func (fixture *lifecycleFixture) publishedHealth() fleet.HealthResponse {
	t := fixture.t
	t.Helper()
	fixture.bundle.dependencies.PublishFleet(context.Background())
	recorder := httptest.NewRecorder()
	fixture.bundle.dependencies.FleetAPI.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var health fleet.HealthResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &health); recorder.Code != http.StatusOK || err != nil {
		t.Fatalf("/api/health = %d, %v: %s", recorder.Code, err, recorder.Body.String())
	}
	return health
}

func degradationOf(health fleet.HealthResponse, kind fleet.DegradationKind) *fleet.Degradation {
	for index := range health.Degradations {
		if health.Degradations[index].Kind == kind {
			return &health.Degradations[index]
		}
	}
	return nil
}

func cmdbEvidenceOf(health fleet.HealthResponse, tenant string) *fleet.TenantIndexEvidence {
	for _, endpoint := range health.Dependencies {
		if endpoint.Role != fleet.EndpointCMDBCache || endpoint.Writer == nil {
			continue
		}
		for index := range endpoint.Writer.Tenants {
			if endpoint.Writer.Tenants[index].TenantID == tenant {
				return &endpoint.Writer.Tenants[index]
			}
		}
	}
	return nil
}

// addressedHostRecords are the fixture's hosts as the writer of target plans
// writes them: under a tenant, with the address a plan's hosts are matched by.
func addressedHostRecords(t *testing.T, topology string) map[string]string {
	t.Helper()
	records := lifecycleHostRecords(topology)
	for field, record := range records {
		var host map[string]any
		if err := json.Unmarshal([]byte(record), &host); err != nil {
			t.Fatal(err)
		}
		host["bk_tenant_id"] = "tenant-a"
		host["target_address"] = map[string]any{"bk_target_ip": host["bk_host_innerip"], "bk_target_cloud_id": 0}
		encoded, err := json.Marshal(host)
		if err != nil {
			t.Fatal(err)
		}
		records[field] = string(encoded)
	}
	return records
}

// The writer empties one tenant's host cache. Every read still succeeds and
// every round still completes, so a deployment ran for days like this with
// its verdict HEALTHY and no strategy on a topology detecting. Through the
// production wiring: the fleet is DEGRADED naming the tenant, the state and
// the strategy, the strategy is on a row of its own waiting on the CMDB cache
// and not on a no-data line, one line says it went in and one that it came
// out, and with the cache back all of it is gone.
func TestAnEmptiedHostCacheDegradesTheFleetAndNamesTheStrategies(t *testing.T) {
	topology := `{"module|31":[{"bk_obj_id":"module","bk_inst_id":31},{"bk_obj_id":"set","bk_inst_id":12},` +
		`{"bk_obj_id":"biz","bk_inst_id":2}]}`
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, edit: func(item map[string]any) {
		item["target"] = []any{}
		item["target_plan"] = map[string]any{"schema_version": 1, "bk_tenant_id": "tenant-a", "model_id": "cw-Host",
			"target_rule": "ip_cloud", "failure_policy": "no_match", "static_targets": []any{}, "dynamic_groups": []any{},
			"dynamic_topologies": []any{map[string]any{"bk_biz_id": 2, "bk_obj_id": "set", "bk_inst_id": 12}}}
	}}, addressedHostRecords(t, topology))
	out := &lockedBuffer{}
	fixture.logger = observability.New(observability.ComponentRuntime, out)
	fixture.replace("alarmd-worker-0")
	ctx := context.Background()
	fixture.serve(false, 95, lifecycleHostA)

	fixture.mustAttempt(1)
	if len(fixture.thresholdEventsFor(lifecycleHostA)) != 1 {
		t.Fatalf("setup: host A's event did not leave with the cache whole")
	}
	before := fixture.publishedHealth()
	if before.Health == fleet.HealthDegraded || degradationOf(before, fleet.DegradationCMDBIndexUnusable) != nil {
		t.Fatalf("before: health %s degradations %+v, want no CMDB standing", before.Health, before.Degradations)
	}
	if evidence := cmdbEvidenceOf(before, "tenant-a"); evidence == nil || evidence.State != metric.CMDBIndexUsable || evidence.Hosts == 0 {
		t.Fatalf("before: tenant-a's index = %+v, want it named usable", evidence)
	}

	key := "tenant-a." + fixture.cfg.PlatformKeyPrefix() + ".cache.cmdb.host"
	if err := fixture.redis.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	_ = fixture.bundle.cmdbIndex.Refresh(ctx)
	if _, reason := fixture.bundle.cmdbIndex.For("tenant-a").Usable(); reason != cmdbcache.IndexEmpty {
		t.Fatalf("setup: tenant-a's index reads %q, want index_empty", reason)
	}
	fixture.mustAttempt(2)
	fixture.mustAttempt(3)
	if len(fixture.thresholdEventsFor(lifecycleHostA)) != 1 {
		t.Fatalf("setup: the topology target admitted a series with the cache empty")
	}
	during := fixture.publishedHealth()
	standing := degradationOf(during, fleet.DegradationCMDBIndexUnusable)
	if during.Health != fleet.HealthDegraded || standing == nil {
		t.Fatalf("with the cache empty: health %s degradations %+v, want DEGRADED with CMDB_INDEX_UNUSABLE", during.Health, during.Degradations)
	}
	for _, want := range []string{"tenant tenant-a: index_empty", "1 strategies' target plans unresolved for it: " + lifecycleStrategyID} {
		if !strings.Contains(standing.Text, want) {
			t.Errorf("standing %q lacks %q", standing.Text, want)
		}
	}
	if strings.Contains(standing.Text, "tenant "+cmdbcache.DefaultTenant+":") || standing.AgeSeconds == nil {
		t.Errorf("standing %+v names the default tenant, whose cache is whole, or no age", standing)
	}
	rows := fixture.tracker.NoData()
	if len(rows) != 1 || rows[0].Kind != fleet.KindTargetUnresolved || rows[0].TargetUnresolved == nil ||
		rows[0].TargetUnresolved.Source != fleet.TargetSourceHostIndex || rows[0].TargetUnresolved.TenantID != "tenant-a" {
		t.Fatalf("rows = %+v, want the strategy waiting on the host index", rows)
	}
	lines := out.linesOf("target_resolution_transition")
	if len(lines) != 1 || !strings.Contains(lines[0], `"WARN"`) || !strings.Contains(lines[0], `"to":"unavailable"`) ||
		!strings.Contains(lines[0], `"source":"host_index"`) || !strings.Contains(lines[0], `"bk_tenant_id":"tenant-a"`) ||
		!strings.Contains(lines[0], `"strategies":1`) || !strings.Contains(lines[0], lifecycleStrategyID) {
		t.Fatalf("lines going in = %q, want one WARN naming tenant, source and strategy", lines)
	}

	for field, record := range addressedHostRecords(t, topology) {
		if err := fixture.redis.HSet(ctx, key, field, record).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.bundle.cmdbIndex.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	fixture.mustAttempt(4)
	after := fixture.publishedHealth()
	if after.Health != before.Health || degradationOf(after, fleet.DegradationCMDBIndexUnusable) != nil {
		t.Fatalf("with the cache back: health %s degradations %+v, want %s", after.Health, after.Degradations, before.Health)
	}
	for _, row := range fixture.tracker.NoData() {
		if row.Kind == fleet.KindTargetUnresolved {
			t.Fatalf("row %+v outlived the outage", row)
		}
	}
	lines = out.linesOf("target_resolution_transition")
	if len(lines) != 2 || !strings.Contains(lines[1], `"INFO"`) || !strings.Contains(lines[1], `"to":"resolved"`) {
		t.Fatalf("lines = %q, want a second, INFO, coming out", lines)
	}
}

// The same emptied cache under a strategy whose target is the item's own
// field, not a target plan. It does not wait: the facts its target is matched
// on are not there, so its records are let in without it and it goes on
// detecting, over hosts the target leaves out as well. The fleet is DEGRADED
// for that too, and says records are let in unmatched, not that nothing waits.
func TestAnEmptiedHostCacheSaysRecordsAreLetInUnmatched(t *testing.T) {
	elsewhere := `{"module|31":[{"bk_obj_id":"module","bk_inst_id":31},{"bk_obj_id":"set","bk_inst_id":99},` +
		`{"bk_obj_id":"biz","bk_inst_id":2}]}`
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, edit: func(item map[string]any) {
		item["target"] = []any{[]any{map[string]any{"field": "host_topo_node", "method": "eq",
			"value": []any{map[string]any{"bk_obj_id": "set", "bk_inst_id": 12}}}}}
	}}, lifecycleHostRecords(elsewhere))
	ctx := context.Background()
	fixture.serve(false, 95, lifecycleHostA)

	fixture.mustAttempt(1)
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 0 {
		t.Fatalf("setup: %d events for a host in another set, with the cache whole", len(events))
	}
	if health := fixture.publishedHealth(); degradationOf(health, fleet.DegradationCMDBIndexUnusable) != nil {
		t.Fatalf("before: degradations %+v", health.Degradations)
	}
	if err := fixture.redis.Del(ctx, "tenant-a."+fixture.cfg.PlatformKeyPrefix()+".cache.cmdb.host").Err(); err != nil {
		t.Fatal(err)
	}
	_ = fixture.bundle.cmdbIndex.Refresh(ctx)
	fixture.mustAttempt(2)
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 1 {
		t.Fatalf("%d events with the cache empty, want the one let in unmatched", len(events))
	}
	during := fixture.publishedHealth()
	standing := degradationOf(during, fleet.DegradationCMDBIndexUnusable)
	if during.Health != fleet.HealthDegraded || standing == nil {
		t.Fatalf("health %s degradations %+v, want DEGRADED with CMDB_INDEX_UNUSABLE", during.Health, during.Degradations)
	}
	for _, want := range []string{"tenant tenant-a: index_empty", "no target plan unresolved for it",
		"let in without being matched against its strategy's own target"} {
		if !strings.Contains(standing.Text, want) {
			t.Errorf("standing %q lacks %q", standing.Text, want)
		}
	}
	if rows := fixture.tracker.NoData(); len(rows) != 0 {
		t.Errorf("rows = %+v, want none: the strategy detects", rows)
	}
}

// The dynamic groups' cache answers a group's key with an error for longer
// than a refresh or two. The group held is served past it, so the strategy
// still detects and nothing else says it: the fleet is DEGRADED with why and
// since when, and not once the key is read again.
func TestTargetGroupsThatKeepFailingToRefreshDegradeTheFleet(t *testing.T) {
	address, client := startPhaseTwoRedis(t)
	ctx := context.Background()
	key := selectorGroupPrefix + "dynamic_group:g1"
	if err := client.Set(ctx, key, hostGroupDocument("1", "2"), 0).Err(); err != nil {
		t.Fatal(err)
	}
	fixture := startLifecycleFixtureOn(t, address, client, lifecycleStrategy{revision: 7, continuous: 1, edit: targetPlanItem("g1")}, nil,
		func(cfg *config.Config) {
			prefix := selectorGroupPrefix
			cfg.PlatformCache.DynamicGroupKeyPrefix = &prefix
		})
	fixture.mu.Lock()
	fixture.byHostID = true
	fixture.mu.Unlock()
	fixture.serve(false, 5, "1", "2")
	fixture.mustAttempt(1)
	if health := fixture.publishedHealth(); degradationOf(health, fleet.DegradationTargetGroupsUnread) != nil {
		t.Fatalf("before: degradations %+v", health.Degradations)
	}
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, key, "field", "value").Err(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.bundle.targetGroups.Refresh(ctx); err == nil {
		t.Fatal("setup: the refresh of a key of another type did not fail")
	}
	// The failure is on the store's clock, the wall's; the endpoint reads its
	// age by the deployment's, which the rounds carry past the bound.
	for round := int64(2); round <= 6; round++ {
		fixture.mustAttempt(round)
	}
	during := fixture.publishedHealth()
	standing := degradationOf(during, fleet.DegradationTargetGroupsUnread)
	if during.Health != fleet.HealthDegraded || standing == nil || !strings.Contains(standing.Text, "WRONGTYPE") {
		t.Fatalf("health %s degradations %+v, want DEGRADED with TARGET_GROUPS_UNREAD saying WRONGTYPE", during.Health, during.Degradations)
	}
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, key, hostGroupDocument("1", "2"), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.bundle.targetGroups.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	fixture.mustAttempt(7)
	if after := fixture.publishedHealth(); degradationOf(after, fleet.DegradationTargetGroupsUnread) != nil {
		t.Fatalf("after: degradations %+v, want it gone", after.Degradations)
	}
}

// The platform's groups beside the host hash fail tenant by tenant, and the
// CMDB cache's evidence names the tenant whose do.
func TestATenantsScopeGroupsThatFailAreNamedOnTheCMDBCache(t *testing.T) {
	_, client := startPhaseTwoRedis(t)
	ctx := context.Background()
	cfg := config.Default()
	cfg.Kafka.LegacyAdapter.SnapshotPrefix = "bk_monitorv3.ce"
	groups, err := buildScopeGroups(cfg, client, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		key := tenant + "." + cfg.PlatformKeyPrefix() + ".cache.cmdb.dynamic_group"
		if err := client.HSet(ctx, key, "g", `{"bk_biz_id":2,"bk_inst_ids":[1],"bk_obj_id":"host","name":"g","id":"g"}`).Err(); err != nil {
			t.Fatal(err)
		}
		groups.ResolveScopeGroup(ctx, tenant, "g", time.Minute)
	}
	broken := "tenant-b." + cfg.PlatformKeyPrefix() + ".cache.cmdb.dynamic_group"
	if err := client.Del(ctx, broken).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, broken, "x", 0).Err(); err != nil {
		t.Fatal(err)
	}
	_ = groups.Refresh(ctx)
	list := withCMDBTenants(func() []fleet.Endpoint {
		return []fleet.Endpoint{{Role: fleet.EndpointCMDBCache, Writer: &fleet.WriterEvidence{}}, {Role: fleet.EndpointStateRedis}}
	}, nil, groups, func() time.Time { return time.Now().Add(5 * time.Minute) })()
	failing := list[0].Writer.ScopeGroups
	if len(failing) != 1 || failing[0].TenantID != "tenant-b" || failing[0].FailingSinceAgeSeconds < 299 || failing[0].FailingReason == "" {
		t.Fatalf("scope groups = %+v, want tenant-b's alone, with since when and why", failing)
	}
	if list[1].Writer != nil {
		t.Fatalf("another endpoint got the evidence: %+v", list[1].Writer)
	}
}

// The states the standing is judged on are the cache's own words.
func TestTheTenantStatesAreTheCachesWords(t *testing.T) {
	minutes := func(count int) time.Time { return time.Unix(100_000, 0).Add(-time.Duration(count) * time.Minute) }
	for _, state := range []string{cmdbcache.IndexNeverLoaded, cmdbcache.IndexStale, cmdbcache.IndexEmpty} {
		healths := []cmdbcache.TenantHealth{{Tenant: "quiet"}, {Tenant: "a", Health: cmdbcache.Health{
			Degraded: true, DegradedReason: state, DegradedSince: minutes(10), UnansweredAt: minutes(1)}}}
		evidence := tenantIndexEvidence(healths, time.Unix(100_000, 0))
		if evidence[0].TenantID != "a" || !evidence[0].Down() || evidence[1].Down() {
			t.Errorf("%s: %+v, want a down and first", state, evidence)
		}
		if want := []metric.CMDBTenantReading{{Tenant: "quiet"}, {Tenant: "a", Degraded: true}}; !slices.Equal(cmdbTenantReadings(healths), want) {
			t.Errorf("%s: the metric reads %+v, want %+v", state, cmdbTenantReadings(healths), want)
		}
	}
}

func targetsGoing(to string, since time.Time, strategies ...string) []fleet.TargetTransition {
	transitions := make([]fleet.TargetTransition, 0, len(strategies))
	for _, strategy := range strategies {
		transitions = append(transitions, fleet.TargetTransition{Target: fleet.TargetRef{QueryGroup: "qg-" + strategy,
			Strategy: fleet.StrategyRef{StrategyID: strategy}}, TenantID: "a", To: to, Source: fleet.TargetSourceHostIndex,
			Reason: "stale", Since: since})
	}
	return transitions
}

// A cache that goes and comes back every minute and stays down leaves its
// last line saying so, and one that comes back for good leaves its last line
// saying that: each direction is held on its own clock, and a line held for
// a strategy that has since gone the other way is not written.
func TestTheLastTransitionLineIsWhereTheTargetIs(t *testing.T) {
	down, up := fleet.TargetBecameUnavailable, fleet.TargetBecameResolved
	for name, flaps := range map[string][]string{
		"stays down": {down, up, down, up, down},
		"comes back": {down, up, down, up},
	} {
		out := &lockedBuffer{}
		now := time.Unix(1_800_000_000, 0)
		write := targetTransitionLines(observability.New(observability.ComponentRuntime, out), func() time.Time { return now })
		for _, to := range flaps {
			write(targetsGoing(to, now, "1"))
			now = now.Add(time.Minute)
		}
		for minute := 0; minute < 40; minute++ {
			write(nil)
			now = now.Add(time.Minute)
		}
		lines, last := out.linesOf("target_resolution_transition"), flaps[len(flaps)-1]
		if len(lines) != 3 || !strings.Contains(lines[2], `"to":"`+last+`"`) {
			t.Errorf("%s: lines = %q, want both directions once and then %s", name, lines, last)
		}
	}
}

// A flapping cache writes each direction at once and then at most every ten
// minutes, and what came between is on the next line, not lost: every
// strategy that went is counted, once.
func TestTargetTransitionLinesHoldWhatTheyDoNotWrite(t *testing.T) {
	out := &lockedBuffer{}
	now := time.Unix(1_800_000_000, 0)
	write := targetTransitionLines(observability.New(observability.ComponentRuntime, out), func() time.Time { return now })
	in := func(strategies ...string) []fleet.TargetTransition {
		return targetsGoing(fleet.TargetBecameUnavailable, now, strategies...)
	}
	write(in("1"))
	now = now.Add(time.Minute)
	write(in("2", "3"))
	now = now.Add(time.Minute)
	write(in("3", "4"))
	if lines := out.linesOf("target_resolution_transition"); len(lines) != 1 {
		t.Fatalf("wrote %d lines inside the interval, want the first: %q", len(lines), lines)
	}
	now = now.Add(9 * time.Minute)
	write(nil)
	lines := out.linesOf("target_resolution_transition")
	if len(lines) != 2 || !strings.Contains(lines[1], `"strategies":3`) || !strings.Contains(lines[1], `["2","3","4"]`) {
		t.Fatalf("lines = %q, want the three held back on the second though nothing more happened", lines)
	}
	// A reference that is gone is not an outage: written, not warned of.
	write([]fleet.TargetTransition{{Target: fleet.TargetRef{Strategy: fleet.StrategyRef{StrategyID: "9"}}, TenantID: "a",
		To: fleet.TargetBecameUnavailable, Source: fleet.TargetSourceReference, Reason: "key_missing", Since: now}})
	lines = out.linesOf("target_resolution_transition")
	if len(lines) != 3 || strings.Contains(lines[2], `"WARN"`) {
		t.Fatalf("lines = %q, want a third at INFO", lines)
	}
}
