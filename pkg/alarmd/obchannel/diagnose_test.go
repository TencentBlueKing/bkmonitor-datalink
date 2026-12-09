// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package obchannel

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

func diagnoseNative(t *testing.T, page map[string]any) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/diagnose":
			_ = json.NewEncoder(w).Encode(page)
		case "/api/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"health": "DEGRADED", "expected": 83, "determined": 83,
				"dependencies": []any{}, "per_replica": []any{"not kept"},
				"source_standing": map[string]any{"kind": "ACCEPTING", "writer_age_seconds": 30},
				"overdue":         map[string]any{"total": 0, "period_unknown": 1, "period_unknown_objects": []any{map[string]any{"query_group": "qg-unread"}}},
				"platform_setting_fields": map[string]any{"replica": "pod-a", "differing": "pod-b",
					"fields": []any{map[string]any{"field": "is_access_bk_data", "source": "VALUES", "enabled": true}}}})
		default:
			w.WriteHeader(404)
		}
	})
}

func infoOp(servers []any) Operation {
	return Operation{ID: "store.info", Summary: "info", Run: func(context.Context, Params) Outcome {
		return Outcome{Value: map[string]any{"servers": servers, "complete": true}, Complete: true}
	}}
}

func findingsOf(t *testing.T, out Response) []DeploymentFinding {
	t.Helper()
	result, _ := out.Result.(map[string]any)
	deployment, _ := result["deployment"].(map[string]any)
	encoded, _ := json.Marshal(deployment["findings"])
	var findings []DeploymentFinding
	_ = json.Unmarshal(encoded, &findings)
	return findings
}

func hasFinding(findings []DeploymentFinding, code, detail string) bool {
	for _, f := range findings {
		if f.Code == code && strings.Contains(f.Detail, detail) {
			return true
		}
	}
	return false
}

// The first page carries the deployment as the existing reads see it: the
// kept health facts, alarmd's Pods, and the Redis servers with the two named
// findings; a part that could not be read is there with its reason. A page
// that proves its coverage is complete and points at the next page.
func TestDiagnoseEnvironmentAddsTheDeploymentToTheFirstPage(t *testing.T) {
	page := map[string]any{"universe": map[string]any{"status": "ok", "count": 83},
		"page": map[string]any{"holds": true, "ids_expected": 20, "rows": 20}, "strategies": []any{}, "next_cursor": "abc_-1"}
	pods := Operation{ID: "k8s.pods", Summary: "pods", Availability: func() Availability { return Availability{Reason: "service_account_not_mounted"} },
		Run: func(context.Context, Params) Outcome { return Outcome{} }}
	info := infoOp([]any{
		map[string]any{"roles": []any{"runtime"}, "address": "a:1", "status": "ok", "fields": map[string]any{"maxmemory_policy": "allkeys-lru", "evicted_keys": "3"}},
		map[string]any{"roles": []any{"strategy_cache"}, "address": "b:1", "status": "ok", "fields": map[string]any{"maxmemory_policy": "noeviction", "evicted_keys": "0"}},
		map[string]any{"roles": []any{"cmdb_cache"}, "address": "c:1", "status": "ok", "fields": map[string]any{}},
		map[string]any{"roles": []any{"target_group"}, "address": "d:1", "status": "dependency_unavailable"},
	})
	c := testChannel(t, &testAuth{}, DiagnoseOperation(diagnoseNative(t, page), []Operation{pods, info}))
	status, out := call(t, c, envelope(c, "invoke", "diagnose.environment", Params{"limit": 20}))
	if status != 200 || !out.Evidence.Complete || len(out.Next) != 1 || out.Next[0].Params["cursor"] != "abc_-1" {
		t.Fatalf("status %d complete %v next %+v", status, out.Evidence.Complete, out.Next)
	}
	result := out.Result.(map[string]any)
	deployment := result["deployment"].(map[string]any)
	fleetFacts := deployment["fleet"].(map[string]any)
	if fleetFacts["health"] != "DEGRADED" || fleetFacts["per_replica"] != nil {
		t.Errorf("fleet = %v, want the kept keys only", fleetFacts)
	}
	// The source's standing comes whole, with what it carries beside the
	// verdict.
	if standing, _ := fleetFacts["source_standing"].(map[string]any); standing == nil ||
		standing["kind"] != "ACCEPTING" || standing["writer_age_seconds"] != 30.0 {
		t.Errorf("source_standing = %v, want it whole", fleetFacts["source_standing"])
	}
	// And the overdue facts, which name the objects without a period.
	if overdue, _ := fleetFacts["overdue"].(map[string]any); overdue == nil || overdue["period_unknown"] != 1.0 {
		t.Errorf("overdue = %v, want the overdue facts with the objects without a period", fleetFacts["overdue"])
	}
	// And the platform settings as the deployment resolves them, so a row
	// whose behaviour follows a setting is read beside its effective value.
	if settings, _ := fleetFacts["platform_setting_fields"].(map[string]any); settings == nil || settings["differing"] != "pod-b" {
		t.Errorf("platform_setting_fields = %v, want the settings with the replica that differs", fleetFacts["platform_setting_fields"])
	}
	if replicas := deployment["replicas"].(map[string]any); replicas["reason"] != "service_account_not_mounted" {
		t.Errorf("replicas = %v", replicas)
	}
	// Every server that answered has a memory standing; the one that did not
	// is its finding only.
	if memory, _ := deployment["redis_memory"].([]any); len(memory) != 3 {
		t.Errorf("redis_memory = %v, want the three answering servers", deployment["redis_memory"])
	}
	findings := findingsOf(t, out)
	for _, want := range []struct{ code, detail string }{
		{FindingRedisEvictionPolicy, "allkeys-lru"}, {FindingRedisEvictedKeys, "evicted_keys=3"},
		{FindingRedisInfoUnknown, "maxmemory_policy not reported"}, {FindingRedisInfoUnknown, "evicted_keys not reported"},
		{FindingRedisInfoUnknown, "dependency_unavailable"}, {FindingPartUnreadable, "service_account_not_mounted"},
	} {
		if !hasFinding(findings, want.code, want.detail) {
			t.Errorf("findings %+v lack %s %s", findings, want.code, want.detail)
		}
	}
	if hasFinding(findings, FindingRedisEvictionPolicy, "noeviction") || hasFinding(findings, FindingRedisEvictedKeys, "evicted_keys=0") {
		t.Errorf("a noeviction server with nothing evicted was flagged: %+v", findings)
	}
}

// A later page has no deployment section; a page that does not hold, or a
// universe that could not be read, is not complete and says why.
func TestDiagnoseEnvironmentIsIncompleteWhenAPageDoesNotProveItself(t *testing.T) {
	later := map[string]any{"universe": map[string]any{"status": "ok", "count": 83},
		"page": map[string]any{"holds": false, "ids_expected": 20, "rows": 19}, "strategies": []any{}}
	c := testChannel(t, &testAuth{}, DiagnoseOperation(diagnoseNative(t, later), nil))
	_, out := call(t, c, envelope(c, "invoke", "diagnose.environment", Params{"cursor": "abc"}))
	result := out.Result.(map[string]any)
	if out.Evidence.Complete || result["deployment"] != nil || len(out.Next) != 0 {
		t.Fatalf("later page: complete %v deployment %v next %v", out.Evidence.Complete, result["deployment"], out.Next)
	}
	unreadable := map[string]any{"universe": map[string]any{"status": "unreadable", "reason": "SOURCE_INCOMPLETE"},
		"page": map[string]any{"holds": false}, "strategies": []any{}}
	c = testChannel(t, &testAuth{}, DiagnoseOperation(diagnoseNative(t, unreadable), nil))
	_, out = call(t, c, envelope(c, "invoke", "diagnose.environment", Params{}))
	if out.Evidence.Complete || !strings.Contains(out.Summary, "SOURCE_INCOMPLETE") || !strings.Contains(out.Summary, "无效") {
		t.Fatalf("unreadable universe: complete %v summary %q", out.Evidence.Complete, out.Summary)
	}
	findings := findingsOf(t, out)
	if !hasFinding(findings, FindingPartUnreadable, "operation not registered") {
		t.Errorf("unregistered parts not named: %+v", findings)
	}
}

// An eviction policy evicts only once used memory reaches maxmemory: a server with no ceiling (maxmemory 0) evicts
// nothing whatever its policy, so its policy is no finding; a server with a ceiling, or one whose ceiling is not
// reported, is held to noeviction.
func TestRedisEvictionPolicyIsAFindingOnlyUnderACeiling(t *testing.T) {
	server := func(role, limit string) map[string]any {
		fields := map[string]any{"maxmemory_policy": "volatile-lru", "evicted_keys": "0", "used_memory": "500"}
		if limit != "" {
			fields["maxmemory"] = limit
		}
		return map[string]any{"roles": []any{role}, "address": role + ":1", "status": "ok", "fields": fields}
	}
	findings, _ := redisFindings(map[string]any{"servers": []any{server("uncapped", "0"), server("capped", "1000"), server("unread", "")}})
	flagged := map[string]bool{}
	for _, f := range findings {
		if f.Code == FindingRedisEvictionPolicy {
			flagged[f.Scope] = true
		}
	}
	if flagged["[uncapped]@uncapped:1"] {
		t.Errorf("a server with no ceiling was flagged for its policy: %+v", findings)
	}
	if !flagged["[capped]@capped:1"] || !flagged["[unread]@unread:1"] {
		t.Errorf("a server with a ceiling, or with one not reported, was not flagged for volatile-lru: %+v", findings)
	}
}

// Memory past 80% of maxmemory is a finding, at 80% it is not: one point on
// each side of the line, with no rounding between them. No limit is no
// finding and reads as "不限" on the standing; a count not reported is an
// unknown, never a pass.
func TestRedisMemoryNearTheLimitIsReportedPastItsLine(t *testing.T) {
	server := func(role, used, limit string) map[string]any {
		fields := map[string]any{"maxmemory_policy": "noeviction", "evicted_keys": "0"}
		if used != "" {
			fields["used_memory"] = used
		}
		if limit != "" {
			fields["maxmemory"] = limit
		}
		return map[string]any{"roles": []any{role}, "address": role + ":1", "status": "ok", "fields": fields}
	}
	findings, memory := redisFindings(map[string]any{"servers": []any{
		server("at", "8000", "10000"), server("past", "8001", "10000"), server("over", "12000", "10000"),
		server("unlimited", "999999", "0"), server("nomax", "1", ""), server("noused", "", "10000"),
	}})
	near := map[string]string{}
	unknown := map[string]string{}
	for _, finding := range findings {
		switch finding.Code {
		case FindingRedisMemoryNearLimit:
			near[finding.Scope] = finding.Detail
		case FindingRedisInfoUnknown:
			unknown[finding.Scope] = finding.Detail
		}
	}
	if _, found := near["[at]@at:1"]; found {
		t.Errorf("exactly 80%% was reported: %v", near)
	}
	if near["[past]@past:1"] != "used_memory=8001 maxmemory=10000 share=80.01%" || near["[over]@over:1"] == "" {
		t.Errorf("past the line not reported with its counts: %v", near)
	}
	if _, found := near["[unlimited]@unlimited:1"]; found {
		t.Errorf("a server without a limit was reported: %v", near)
	}
	if unknown["[nomax]@nomax:1"] != "maxmemory not reported" || unknown["[noused]@noused:1"] != "used_memory not reported" {
		t.Errorf("unreported counts not named unknown: %v", unknown)
	}
	shares := map[string]string{}
	for _, standing := range memory {
		shares[standing.Scope] = standing.Share
	}
	if shares["[unlimited]@unlimited:1"] != "不限" || shares["[at]@at:1"] != "80.00%" || shares["[nomax]@nomax:1"] != "未知" || len(memory) != 6 {
		t.Errorf("standings %+v", memory)
	}
}

// The diagnosis has the time of its parts: the diagnosis read, then the
// deployment parts side by side, each under its own operation's time. A part
// that runs out of its own time is that part's finding; the page and the
// other parts stand, and the whole takes the longest part, not their sum.
func TestDiagnoseEnvironmentHasItsPartsTimeAndKeepsThePageOnASlowPart(t *testing.T) {
	page := map[string]any{"universe": map[string]any{"status": "ok", "count": 1},
		"page": map[string]any{"holds": true, "ids_expected": 1, "rows": 1}, "strategies": []any{}}
	slow := func(id string) Operation {
		return Operation{ID: id, Summary: id, ExecutionTimeout: time.Second, Run: func(ctx context.Context, _ Params) Outcome {
			<-ctx.Done()
			return Outcome{Error: &Failure{Code: "request_timeout", Message: "ran out of its time"}}
		}}
	}
	op := DiagnoseOperation(diagnoseNative(t, page), []Operation{slow("k8s.pods"), slow("store.info")})
	if op.ExecutionTimeout != fleet.DiagnosisReadTimeout+RequestTimeout {
		t.Fatalf("budget %v, want the diagnosis read plus the longest part (%v)", op.ExecutionTimeout, fleet.DiagnosisReadTimeout+RequestTimeout)
	}
	long := DiagnoseOperation(diagnoseNative(t, page), []Operation{{ID: "store.info", ExecutionTimeout: 10 * time.Second}})
	if long.ExecutionTimeout != fleet.DiagnosisReadTimeout+10*time.Second {
		t.Fatalf("budget %v with a 10 s part", long.ExecutionTimeout)
	}
	c := testChannel(t, &testAuth{}, op)
	started := time.Now()
	status, out := call(t, c, envelope(c, "invoke", "diagnose.environment", Params{"limit": 20}))
	if took := time.Since(started); took > 1800*time.Millisecond {
		t.Fatalf("took %v: the parts ran one after another or past their own time", took)
	}
	if status != 200 || out.Error != nil {
		t.Fatalf("status %d error %+v: the page was dropped for a slow part", status, out.Error)
	}
	findings := findingsOf(t, out)
	if !hasFinding(findings, FindingPartUnreadable, "request_timeout") {
		t.Fatalf("findings %+v, want the slow parts named unreadable", findings)
	}
}
