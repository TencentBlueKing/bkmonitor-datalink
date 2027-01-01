// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package obchannel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func slotFixture(t *testing.T) SlotPlan {
	t.Helper()
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{
		Provider: execution.ProviderUQ, ProviderRouteRef: "uq", TenantID: "fixture", BusinessID: "2", SpaceScope: "bkcc__2",
		QueryList:   []execution.QueryClause{{DataSource: "bkmonitor", TableID: "system.cpu", FieldName: "usage", ReferenceName: "a", Driver: "influxdb", TimeField: "time"}},
		MetricMerge: "a", StepMillis: 60000, AlignmentMillis: 60000, DownSampleRange: execution.DownSampleNone, Timezone: "UTC",
		Normalization: execution.DatasetNormalizationSpec{DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("a", 64), NormalizationDigest: strings.Repeat("b", 64), IdentityFields: []string{"host"}, SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
			SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
			SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
			ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value", ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	window := execution.QueryWindow{Start: 1700000000, End: 1700000060}
	spec, err := execution.BuildPhysicalQuerySpec(execution.PhysicalQuerySpec{PlanFacts: facts, LogicalWindow: window, ProviderRange: window, AcceptedRange: window, RequiredColumns: []string{"value"}})
	if err != nil {
		t.Fatal(err)
	}
	return SlotPlan{Contract: execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "fixture-qg", EvaluationTime: 1700000060}, SnapshotRevision: "snapshot", QueryRevision: facts.QueryRevision, ScheduleRevision: "schedule", ScheduleSegmentStart: 1699999000, DuePlanSetDigest: "due"}, ObjectDigest: execution.ObjectDigest(strings.Repeat("c", 64)),
		Prepared: access.PreparedExecution{Queries: []access.PlannedQuery{{Spec: spec, Requirements: []execution.DataRequirement{{RequirementID: "primary", DatasetName: "primary", Role: execution.InputRolePrimary}}}}}}
}

func jsonParams(t *testing.T, params Params) Params {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var result Params
	if err := decoder.Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSlotPreviewReferencesAndReadOnlyRequery(t *testing.T) {
	plan := slotFixture(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/query/ts" {
			t.Error("wrong UQ path")
		}
		_, _ = w.Write([]byte(`{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["fixture-host"],"values":[[1700000000000,42]]}],"is_partial":false}`))
	}))
	defer server.Close()
	client, err := uq.NewDiagnosticClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var resolveError error
	ops := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, resolveError }, UQ: client,
		Evidence: func(context.Context, execution.SlotIdentity) (SlotEvidence, error) {
			return SlotEvidence{Records: []json.RawMessage{}, Samples: []json.RawMessage{}, Complete: true}, nil
		}})
	p := jsonParams(t, slotParams(slotContext(plan)))
	preview := ops[0].Run(context.Background(), p)
	if preview.Error != nil || !preview.Complete || requests.Load() != 0 || len(preview.Next) != 1 {
		t.Fatalf("preview=%+v requests=%d", preview, requests.Load())
	}
	view := preview.Value.(SlotGetResult)
	if view.Kind != "reconstructed_from_contract" || view.HistoricalInputComplete || len(view.Queries) != 1 {
		t.Fatalf("view=%+v", view)
	}
	params := jsonParams(t, preview.Next[0].Params)
	for _, tc := range []struct{ field, value, code string }{
		{"contract_digest", strings.Repeat("0", 64), "slot_contract_changed"},
		{"physical_query_digest", strings.Repeat("0", 64), "query_reference_unknown"},
		{"request_digest", strings.Repeat("0", 64), "query_request_changed"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			bad := jsonParams(t, params)
			bad[tc.field] = tc.value
			out := ops[1].Run(context.Background(), bad)
			if out.Error == nil || out.Error.Code != tc.code || requests.Load() != 0 {
				t.Fatalf("out=%+v requests=%d", out, requests.Load())
			}
		})
	}
	resolveError = ErrHistoricalContractUnavailable
	missing := ops[1].Run(context.Background(), params)
	if missing.Error == nil || missing.Error.Code != "historical_contract_unavailable" || requests.Load() != 0 {
		t.Fatal(missing)
	}
	resolveError = nil
	out := ops[1].Run(context.Background(), params)
	if out.Error != nil || !out.Complete || requests.Load() != 1 {
		t.Fatalf("out=%+v requests=%d", out, requests.Load())
	}
	result := out.Value.(SlotQueryResult)
	if result.Kind != "requery_now" || result.QueriedAt.IsZero() || len(result.Query.Series) != 1 || result.Query.ReturnedPoints != 1 || string(result.Query.Series[0].Points[0].Value) != "42" {
		t.Fatalf("result=%+v", result)
	}
	// A diagnostic display filter cannot alter the original query semantics.
	params["series_digest"] = result.Query.Series[0].SeriesDigest
	filtered := ops[1].Run(context.Background(), params)
	if !filtered.Complete || filtered.Value.(SlotQueryResult).Query.RequestDigest != result.Query.RequestDigest {
		t.Fatal(filtered)
	}
}

// A realtime Query Group's Slot reads a Kafka topic, so there is no request to show nor a query to run again: slot.get
// says what it read and offers no slot.query, and slot.query, asked all the same, names why and asks UQ nothing - where
// it used to send UQ a query with no expression, and answer with UQ's refusal of it.
func TestASlotReadFromKafkaIsNotAskedOfUQ(t *testing.T) {
	plan := slotFixture(t)
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderRealtime, TenantID: "fixture",
		BusinessID: "2", SpaceScope: "bkcc__2", StepMillis: 60000, AlignmentMillis: 60000, Timezone: "UTC",
		Realtime: &execution.RealtimeInputFacts{ResultTableID: "system.cpu", Cluster: "inner", Topic: "cpu-topic",
			SourceKind: contract.RealtimeSourceKinds()[0], PeriodSeconds: execution.RealtimePeriodSeconds},
		Normalization: plan.Prepared.Queries[0].Spec.PlanFacts.Normalization})
	if err != nil {
		t.Fatal(err)
	}
	spec := plan.Prepared.Queries[0].Spec
	spec.PlanFacts, spec.Digest = facts, ""
	spec.RealtimeItem = &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: strings.Repeat("d", 32)}
	if spec, err = execution.BuildPhysicalQuerySpec(spec); err != nil {
		t.Fatal(err)
	}
	plan.Prepared.Queries[0].Spec = spec
	// A second strategy of the group, reading the same topic.
	second := plan.Prepared.Queries[0]
	second.Spec.Digest, second.Spec.RealtimeItem = "", &contract.RealtimeItemKey{StrategyID: 8, ItemID: 1, QueryMD5: strings.Repeat("d", 32)}
	if second.Spec, err = execution.BuildPhysicalQuerySpec(second.Spec); err != nil {
		t.Fatal(err)
	}
	plan.Prepared.Queries = append(plan.Prepared.Queries, second)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(http.StatusBadRequest) }))
	defer server.Close()
	client, err := uq.NewDiagnosticClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ops := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, nil }, UQ: client})
	params := slotParams(slotContext(plan))
	got := ops[0].Run(context.Background(), jsonParams(t, params))
	said := 0
	for _, limitation := range got.Limitations {
		if limitation == slotRealtimeInput {
			said++
		}
	}
	if got.Error != nil || len(got.Next) != 0 || said != 1 {
		t.Fatalf("slot.get = %+v, want what it read, said once, and no slot.query offered", got)
	}
	query := got.Value.(SlotGetResult).Queries[0]
	if query.Request != nil || query.Realtime == nil || *query.Realtime != (SlotRealtimeInput{ResultTable: "system.cpu", Topic: "cpu-topic"}) {
		t.Fatalf("slot.get's query reads %+v, asks %+v; want the table's topic and no request", query.Realtime, query.Request)
	}
	params["contract_digest"], params["physical_query_digest"], params["request_digest"] = slotContext(plan).ContractDigest, string(spec.Digest), strings.Repeat("0", 64)
	again := ops[1].Run(context.Background(), jsonParams(t, params))
	if again.Error == nil || again.Error.Code != "query_not_requeryable" || requests.Load() != 0 {
		t.Fatalf("slot.query = %+v with %d requests of UQ, want query_not_requeryable and none", again, requests.Load())
	}
}

func TestSlotDefaultOwnerAndExplicitReplica(t *testing.T) {
	plan := slotFixture(t)
	client, _ := uq.NewDiagnosticClient("http://uq.invalid", "fixture", &http.Client{})
	ops := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, nil }, UQ: client})
	preview := ops[0].Run(context.Background(), jsonParams(t, slotParams(slotContext(plan))))
	params := jsonParams(t, preview.Next[0].Params)
	_, target, err := invocationParams(ops[1], params)
	if err != nil || target.OwnerQueryGroup != "fixture-qg" || target.Replica != "" {
		t.Fatalf("%+v %v", target, err)
	}
	params["replica"] = "other-worker"
	_, target, err = invocationParams(ops[1], params)
	if err != nil || target.Replica != "other-worker" || target.OwnerQueryGroup != "" {
		t.Fatalf("%+v %v", target, err)
	}
	_, target, err = invocationParams(ops[0], jsonParams(t, slotParams(slotContext(plan))))
	if err != nil || target != (Target{}) {
		t.Fatal("shared Slot preview acquired an implicit process target")
	}
	c := testChannel(t, &testAuth{}, ops...)
	if describe(c.ops["slot.query"])["default_owner_parameter"] != "query_group" {
		t.Fatal("default targeting is undiscoverable")
	}
	params["free_query"] = "arbitrary"
	if _, _, err = invocationParams(ops[1], params); err == nil {
		t.Fatal("free UQ query accepted")
	}
	delete(params, "free_query")
	delete(params, "replica")
	status, response := call(t, c, envelope(c, "invoke", "slot.query", params))
	if status != 503 || response.Error == nil || response.Error.Code != "target_routing_unavailable" {
		t.Fatalf("silently executed on entry: %+v", response)
	}
}

func TestObjectNextUsesOnlyKnownSlotIdentity(t *testing.T) {
	p := Params{"query_group": "fixture-qg"}
	var out Outcome
	objectSlotNext(&out, p, map[string]any{"records": []any{
		map[string]any{"slot_identity_known": false, "query_group_key": "fixture-qg", "evaluation_time": json.Number("12")},
		map[string]any{"slot_identity_known": true, "query_group_key": "other", "evaluation_time": json.Number("13")},
		map[string]any{"slot_identity_known": true, "query_group_key": "fixture-qg", "evaluation_time": json.Number("14")},
		map[string]any{"slot_identity_known": true, "query_group_key": "fixture-qg", "evaluation_time": json.Number("14")},
	}})
	if len(out.Next) != 1 || out.Next[0].Operation != "slot.get" || out.Next[0].Params["evaluation_time"] != int64(14) {
		t.Fatal(out.Next)
	}
}

// The Slot names the publication its Segment began under. Beside the latest
// one it says whether they are the same, and explains the difference only
// when there is one; a latest publication that cannot be read is said, and
// no latest is claimed.
func TestSlotGetSetsTheLatestPublicationBesideTheSlotsOwn(t *testing.T) {
	plan := slotFixture(t)
	client, err := uq.NewDiagnosticClient("http://127.0.0.1:1", "fixture", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	latest := SlotPublication{SnapshotRevision: "newer", PublicationEpoch: 20}
	var latestErr error
	get := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, nil }, UQ: client,
		LatestPublication: func(context.Context) (SlotPublication, error) { return latest, latestErr }})[0]
	p := jsonParams(t, slotParams(slotContext(plan)))

	view := get.Run(context.Background(), p).Value.(SlotGetResult)
	if view.LatestPublication == nil || view.LatestPublication.SnapshotRevision != "newer" || view.LatestPublication.PublicationEpoch != 20 ||
		view.LatestPublication.SameAsSlot || view.Slot.SnapshotRevision != "snapshot" {
		t.Fatalf("latest beside the Slot = %+v (slot %s)", view.LatestPublication, view.Slot.SnapshotRevision)
	}
	if !strings.Contains(view.SnapshotNote, "execution content") || !strings.Contains(view.SnapshotNote, "decided by object_digest") ||
		strings.Contains(view.SnapshotNote, "running now") {
		t.Fatalf("an older Slot publication is not explained: %q", view.SnapshotNote)
	}

	latest = SlotPublication{SnapshotRevision: "snapshot", PublicationEpoch: 19}
	view = get.Run(context.Background(), p).Value.(SlotGetResult)
	if view.LatestPublication == nil || !view.LatestPublication.SameAsSlot || view.SnapshotNote != "" {
		t.Fatalf("the same publication was explained as different: %+v %q", view.LatestPublication, view.SnapshotNote)
	}

	latestErr = errors.New("catalog unavailable")
	out := get.Run(context.Background(), p)
	view = out.Value.(SlotGetResult)
	if view.LatestPublication != nil || view.SnapshotNote != "" || !strings.Contains(strings.Join(out.Limitations, "\n"), "latest publication could not be read") {
		t.Fatalf("an unreadable latest publication was not said: %+v %v", view.LatestPublication, out.Limitations)
	}

	without := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, nil }, UQ: client})[0]
	if view := without.Run(context.Background(), p).Value.(SlotGetResult); view.LatestPublication != nil || view.SnapshotNote != "" {
		t.Fatalf("a latest publication was claimed with no reader: %+v", view)
	}
}

// slot.get says the read hold the Slot was frozen with and where it was read
// from; a zero read from no record says what it rests on, and one from a
// record does not.
func TestSlotGetSaysTheReadHoldAndWhereItWasReadFrom(t *testing.T) {
	plan := slotFixture(t)
	client, err := uq.NewDiagnosticClient("http://127.0.0.1:1", "fixture", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		basis  string
		hold   int64
		caveat bool
	}{{ReadHoldNoRecord, 0, true}, {ReadHoldFromRecord, 60_000, false}, {ReadHoldFromProgress, 0, false}} {
		plan.ReadHoldBasis, plan.Contract.ReadHoldMillis = tc.basis, tc.hold
		get := SlotOperations(SlotOptions{Resolve: func(context.Context, execution.SlotIdentity) (SlotPlan, error) { return plan, nil }, UQ: client})[0]
		out := get.Run(context.Background(), jsonParams(t, slotParams(slotContext(plan))))
		view := out.Value.(SlotGetResult)
		if view.Slot.ReadHoldMillis != tc.hold || view.Slot.ReadHoldBasis != tc.basis {
			t.Fatalf("%s: slot %+v, want hold %d read from %s", tc.basis, view.Slot, tc.hold, tc.basis)
		}
		said := strings.Contains(strings.Join(out.Limitations, "\n"), "keeps no read hold record")
		if said != tc.caveat {
			t.Fatalf("%s: limitations %v, want the no-record caveat %t", tc.basis, out.Limitations, tc.caveat)
		}
	}
}

// A re-query may take the budget its Slot froze for the query, with a margin,
// within the operation's execution timeout, which the operation declares.
func TestARequeryTakesItsSlotsFrozenBudget(t *testing.T) {
	query := func(budget time.Duration) access.PlannedQuery {
		return access.PlannedQuery{ReadyAtUnixMilli: 1_000_000, DeadlineUnixMilli: 1_000_000 + budget.Milliseconds()}
	}
	for budget, want := range map[time.Duration]time.Duration{39 * time.Second: 44 * time.Second, 3 * time.Minute: MaxExecutionTimeout - requeryMargin, 0: requeryMargin} {
		if got := requeryBudget(query(budget)); got != want {
			t.Errorf("frozen %v: re-query %v, want %v", budget, got, want)
		}
	}
	for _, op := range SlotOperations(SlotOptions{}) {
		if op.ID == "slot.query" && op.ExecutionTimeout != MaxExecutionTimeout {
			t.Fatalf("slot.query declares %v, want %v", op.ExecutionTimeout, MaxExecutionTimeout)
		}
	}
}

// slot.query advertises the bounds it enforces - the Slot's frozen budget up
// to the execution ceiling, the production decode limits - not slot.get's
// catalog-read timeout and preview caps.
func TestSlotQueryAdvertisesTheBoundsItEnforces(t *testing.T) {
	limitsOf := map[string]map[string]any{}
	for _, op := range SlotOperations(SlotOptions{}) {
		limitsOf[op.ID], _ = op.Limits.(map[string]any)
	}
	query, get := limitsOf["slot.query"], limitsOf["slot.get"]
	decode := uq.DiagnosticLimits()
	want := map[string]any{"timeout_ms": (MaxExecutionTimeout - requeryMargin).Milliseconds(),
		"uq_series_bytes": decode.MaxSeriesBytes, "uq_series": decode.MaxSeries, "uq_records": decode.MaxRecords}
	for key, value := range want {
		if query[key] != value {
			t.Errorf("slot.query %s = %v, want %v", key, query[key], value)
		}
	}
	if get["timeout_ms"] != RequestTimeout.Milliseconds() {
		t.Errorf("slot.get timeout_ms = %v, want its catalog-read bound %v", get["timeout_ms"], RequestTimeout.Milliseconds())
	}
}
