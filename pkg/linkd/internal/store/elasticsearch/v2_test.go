// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
	"linkd/internal/store/storetest"
)

func TestSchemaV4TemplateIncludesWhitespaceAnalyzerAndTotalFieldsLimit(t *testing.T) {
	t.Parallel()
	templates := map[string]map[string]any{}
	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		templates[request.URL.Path] = body
		return managerJSONResponse(http.StatusOK, `{"acknowledged":true}`), nil
	})
	router, err := NewBucketRouter("linkd-v4", BucketConfig{
		EventBucketDays: 7, AlertHistoryBucketDays: 7, AlertLogBucketDays: 7,
		ActiveAlertRefreshInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := New(transport, router, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureSchema(context.Background(), router.SchemaConfig()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"/_index_template/linkd-v4-events-template",
		"/_index_template/linkd-v4-alerts-active-template",
		"/_index_template/linkd-v4-alert-history-template",
	} {
		body, ok := templates[name]
		if !ok {
			t.Fatalf("missing template %s", name)
		}
		if body["version"] != float64(4) {
			t.Fatalf("%s version=%v, want 4", name, body["version"])
		}
		tmpl := body["template"].(map[string]any)
		settings := tmpl["settings"].(map[string]any)
		if settings["index.mapping.total_fields.limit"] != float64(totalFieldsLimit) {
			t.Fatalf("%s total_fields.limit=%v", name, settings["index.mapping.total_fields.limit"])
		}
		analysis := settings["analysis"].(map[string]any)
		analyzer := analysis["analyzer"].(map[string]any)[whitespaceAnalyzerName].(map[string]any)
		if analyzer["type"] != "custom" || analyzer["tokenizer"] != "whitespace" {
			t.Fatalf("%s analyzer=%#v", name, analyzer)
		}
		charFilter := analysis["char_filter"].(map[string]any)[whitespaceAnalyzerName].(map[string]any)
		if charFilter["type"] != "pattern_replace" || charFilter["pattern"] != "(.+?)" || charFilter["replacement"] != "$1 " {
			t.Fatalf("%s char_filter=%#v", name, charFilter)
		}
	}
	// AlertLog 不应被注入文本分词器。
	logTmpl := templates["/_index_template/linkd-v4-alert-logs-template"]["template"].(map[string]any)
	if _, hasAnalysis := logTmpl["settings"].(map[string]any)["analysis"]; hasAnalysis {
		t.Fatal("alert log template should not declare whitespace analyzer")
	}
}

func TestElasticsearchSearchEventsV2QueryAndPagination(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	e1 := storetest.Event("tenant-1", "evt-1", "fp-1", "critical")
	e1.BKBizID = 2
	e1.Title = "MySQL 主库延迟"
	e1.OccurredAt = now
	e1.ExtraData = domain.JSONObject{"region": json.RawMessage(`"华东"`)}
	e1.RelatedAlertIDs = []string{"alert-1"}
	e2 := storetest.Event("tenant-1", "evt-2", "fp-2", "critical")
	e2.BKBizID = 2
	e2.OccurredAt = now.Add(-time.Minute)
	e2.RelatedAlertIDs = []string{"alert-1"}

	procTime := now.Add(time.Second)
	proc := store.EventProcessing{State: domain.EventProcessStateAccepted, Outcome: "created", ProcessedAt: &procTime}
	src1, err := encodeEventDocument(e1, proc)
	if err != nil {
		t.Fatal(err)
	}
	src2, err := encodeEventDocument(e2, proc)
	if err != nil {
		t.Fatal(err)
	}

	var capturedBody map[string]any
	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost || !strings.HasSuffix(request.URL.Path, "/_search") {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
		if err := json.NewDecoder(request.Body).Decode(&capturedBody); err != nil {
			t.Fatal(err)
		}
		resp := map[string]any{
			"hits": map[string]any{
				"hits": []map[string]any{
					{"_index": "linkd-test-events", "_id": documentID(e1.BKTenantID, e1.EventID), "_seq_no": 1, "_primary_term": 1, "_source": json.RawMessage(src1), "sort": []any{now.UnixNano(), e1.EventID}},
					{"_index": "linkd-test-events", "_id": documentID(e2.BKTenantID, e2.EventID), "_seq_no": 2, "_primary_term": 1, "_source": json.RawMessage(src2), "sort": []any{e2.OccurredAt.UnixNano(), e2.EventID}},
				},
			},
		}
		raw, _ := json.Marshal(resp)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	bizID := int64(2)
	from := now.Add(-time.Hour)
	res, err := repo.SearchEventsV2(context.Background(), store.EventSearchV2Query{
		BKTenantID:       "tenant-1",
		BKBizID:          &bizID,
		OccurredFrom:     &from,
		ProcessingStates: []domain.EventProcessState{domain.EventProcessStateAccepted},
		RelatedAlertIDs:  []string{"alert-1"},
		Query:            "MySQL 主库",
		PhraseMatch:      true,
		ExtraDataFilters: map[string][]string{"region": {"华东"}},
		Limit:            1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].Event.EventID != "evt-1" || res.NextSearchAfter == "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	boolQ := capturedBody["query"].(map[string]any)["bool"].(map[string]any)
	must := boolQ["must"].([]any)
	if len(must) != 1 || must[0].(map[string]any)["multi_match"].(map[string]any)["type"] != "phrase" {
		t.Fatalf("unexpected must clause: %#v", must)
	}
	sortSpec := capturedBody["sort"].([]any)
	if len(sortSpec) != 2 {
		t.Fatalf("unexpected sort: %#v", sortSpec)
	}

	// 验证第二页透传 search_after。
	if _, err := repo.SearchEventsV2(context.Background(), store.EventSearchV2Query{
		BKTenantID:  "tenant-1",
		SearchAfter: res.NextSearchAfter,
		Limit:       1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := capturedBody["search_after"]; !ok {
		t.Fatalf("search_after was not sent on next page: %#v", capturedBody)
	}
}

func TestElasticsearchSearchAlertsV2DeduplicatesArchiveCopies(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	a1 := storetest.Alert("tenant-1", "alert-1", "evt-1", "fp-1", "critical")
	a1.BeginAt = now
	a1.ResponseState = domain.AlertResponseStateActive
	a1.PolicyTagKeys = []string{"tag-core"}
	a1.Disposal = &domain.AlertDisposal{Status: domain.AlertDisposalStatusManual, Assignees: []string{"alice"}}
	src1, err := encodeAlertDocument(a1)
	if err != nil {
		t.Fatal(err)
	}

	var capturedBody map[string]any
	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(request.Body).Decode(&capturedBody); err != nil {
			t.Fatal(err)
		}
		// 模拟 active 与 history 同返回 alert-1 的归档重叠期。
		resp := map[string]any{
			"hits": map[string]any{
				"hits": []map[string]any{
					{"_index": "linkd-test-alerts-active", "_id": alertDocumentID(a1), "_seq_no": 1, "_primary_term": 1, "_source": json.RawMessage(src1), "sort": []any{now.UnixNano(), a1.AlertID}},
					{"_index": "linkd-test-alert-history", "_id": alertDocumentID(a1), "_seq_no": 1, "_primary_term": 1, "_source": json.RawMessage(src1), "sort": []any{now.UnixNano(), a1.AlertID}},
				},
			},
		}
		raw, _ := json.Marshal(resp)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	res, err := repo.SearchAlertsV2(context.Background(), store.AlertSearchV2Query{
		BKTenantID:       "tenant-1",
		Statuses:         []domain.AlertStatus{domain.AlertStatusActive},
		ResponseStates:   []domain.AlertResponseState{domain.AlertResponseStateActive},
		DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusManual},
		Assignees:        []string{"alice"},
		PolicyTags:       []string{"tag-core", "12"},
		Query:            "CPU high",
		Limit:            10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].Alert.AlertID != "alert-1" || res.NextSearchAfter != "" {
		t.Fatalf("duplicate archive hit not folded: %+v", res)
	}
	if _, hasCollapse := capturedBody["collapse"]; hasCollapse {
		t.Fatal("search_after alert v2 query must not emit ES collapse")
	}
}

func TestElasticsearchUpdateAlertDisposalRetriesOnConflict(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	alert := storetest.Alert("tenant-1", "alert-1", "evt-1", "fp-1", "warning")
	alert.UpdateAt = now
	src, err := encodeAlertDocument(alert)
	if err != nil {
		t.Fatal(err)
	}

	updateCalls := 0
	var lastScript map[string]any
	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/_doc/"):
			resp := map[string]any{
				"_index": "linkd-test-alerts", "_id": alertDocumentID(alert),
				"_seq_no": updateCalls + 1, "_primary_term": 1, "found": true,
				"_source": json.RawMessage(src),
			}
			raw, _ := json.Marshal(resp)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		case request.Method == http.MethodPost && strings.Contains(request.URL.Path, "/_update/"):
			updateCalls++
			var body map[string]any
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			lastScript = body["script"].(map[string]any)
			if updateCalls == 1 {
				return managerJSONResponse(http.StatusConflict, `{"error":{"type":"version_conflict_engine_exception","reason":"conflict"}}`), nil
			}
			raw, _ := json.Marshal(indexResponse{Index: "linkd-test-alerts", ID: alertDocumentID(alert), SeqNo: 3, PrimaryTerm: 1})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		default:
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
			return nil, nil
		}
	})
	repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	err = repo.UpdateAlertDisposal(context.Background(), "tenant-1", "alert-1", domain.AlertDisposal{
		Status:    domain.AlertDisposalStatusTicket,
		TicketID:  "ITSM-1001",
		Assignees: []string{"bob", "alice"},
		UpdatedAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updateCalls != 2 {
		t.Fatalf("expected 2 update attempts (1 conflict + 1 retry), got %d", updateCalls)
	}
	source := lastScript["source"].(string)
	if !strings.Contains(source, "ctx._source.disposal") || strings.Contains(source, "ctx._source.status") {
		t.Fatalf("unexpected disposal update script: %q", source)
	}
	params := lastScript["params"].(map[string]any)
	disposalMap := params["disposal"].(map[string]any)
	if !reflect.DeepEqual(disposalMap["assignees"], []any{"alice", "bob"}) {
		t.Fatalf("assignees not normalized: %#v", disposalMap["assignees"])
	}
}

func TestElasticsearchUpdateEventEnrichAndProcessCAS(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	ev := storetest.Event("tenant-1", "evt-1", "fp-1", "warning")
	ev.Title = "raw title"
	ev.OccurredAt, ev.ProducedAt, ev.ReceivedAt, ev.CreateAt = now, now, now, now
	ev.SourceFactDigest = ev.ComputeSourceFactDigest()
	src, err := encodeEventDocument(ev, store.NewUnprocessedEventProcessing())
	if err != nil {
		t.Fatal(err)
	}
	docID := documentID(ev.BKTenantID, ev.EventID)
	token, err := encodeVersion(versionPayload{Index: "linkd-test-events", DocumentID: docID, SeqNo: 5, PrimaryTerm: 2})
	if err != nil {
		t.Fatal(err)
	}

	var putQuery string
	var putDoc eventDocument
	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/linkd-test-events/_doc/"+docID:
			resp := map[string]any{"_index": "linkd-test-events", "_id": docID, "_seq_no": 5, "_primary_term": 2, "found": true, "_source": json.RawMessage(src)}
			raw, _ := json.Marshal(resp)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		case request.Method == http.MethodPut && request.URL.Path == "/linkd-test-events/_doc/"+docID:
			putQuery = request.URL.RawQuery
			if err := json.NewDecoder(request.Body).Decode(&putDoc); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(indexResponse{Index: "linkd-test-events", ID: docID, SeqNo: 6, PrimaryTerm: 2})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		default:
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
			return nil, nil
		}
	})
	repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	next := ev.Clone()
	next.Title = "enriched title"
	next.BKBizID = 7
	next.RelatedAlertIDs = []string{"alert-1"}
	next.RawOverrides = []domain.RawFieldOverride{
		{Path: "title", Existed: true, Value: "raw title"},
		{Path: "bk_biz_id", Existed: true, Value: int64(0)},
	}
	enrichedAt := now.Add(time.Second)
	next.EnrichStatus = domain.EnrichStatusSucceeded
	next.EnrichedAt = &enrichedAt
	next.EnrichConfigDigest = "sha256:cfg"
	next.EnrichPolicyID = "enrich-1"
	next.EnrichPolicyVersion = 2
	next.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}
	processedAt := enrichedAt.Add(time.Second)
	updated, err := repo.UpdateEventEnrichAndProcess(context.Background(), next, store.EventProcessing{
		State:       domain.EventProcessStateAccepted,
		Outcome:     "created",
		ProcessedAt: &processedAt,
	}, token)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(putQuery, "if_seq_no=5") || !strings.Contains(putQuery, "if_primary_term=2") {
		t.Fatalf("missing CAS query params: %q", putQuery)
	}
	if putDoc.Title != "enriched title" || putDoc.BKBizID != 7 || putDoc.Processing.State != domain.EventProcessStateAccepted {
		t.Fatalf("unexpected putDoc: %+v", putDoc)
	}
	if updated.Version == token {
		t.Fatal("version token did not advance")
	}

	// 锚点被改写时必须返回 ErrInvalidTransition。
	badAnchor := next.Clone()
	badAnchor.Fingerprint = "mutated-fp"
	if _, err := repo.UpdateEventEnrichAndProcess(context.Background(), badAnchor, store.EventProcessing{
		State:       domain.EventProcessStateAccepted,
		Outcome:     "created",
		ProcessedAt: &processedAt,
	}, token); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("anchor mutation err=%v, want ErrInvalidTransition", err)
	}
}

func TestElasticsearchSearchV2RetriesOnlyV4IndicesOnLegacyUnindexedError(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	ev := domain.Event{
		BKTenantID:         "tenant-1",
		EventSourceID:      "src-1",
		EventSourceVersion: 1,
		RelatedAlertIDs:    []string{"alert-v4-1"},
		EventID:            "ev-v4-1",
		Fingerprint:        "fp-1",
		Severity:           "fatal",
		Action:             domain.EventActionTriggered,
		Title:              "CPU 过载",
		Dimensions:         domain.DimensionMap{},
		Labels:             domain.DimensionMap{},
		SourceRawData:      domain.JSONObject{},
		ExtraData:          domain.JSONObject{},
		OccurredAt:         now,
		ProducedAt:         now,
		ReceivedAt:         now,
		CreateAt:           now,
	}
	src, err := encodeEventDocument(ev, store.EventProcessing{State: domain.EventProcessStateAccepted, Outcome: "created", ProcessedAt: &now})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("mixed_v3_and_v4_retries_v4_only", func(t *testing.T) {
		var paths []string
		transport := transportFunc(func(request *http.Request) (*http.Response, error) {
			paths = append(paths, request.Method+" "+request.URL.Path)
			switch {
			case request.Method == http.MethodPost && request.URL.Path == "/linkd-test-events/_search":
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body: io.NopCloser(strings.NewReader(`{
						"error":{
							"type":"search_phase_execution_exception",
							"reason":"all shards failed",
							"root_cause":[{"type":"query_shard_exception","reason":"failed to create query: Cannot search on field [content] since it is not indexed."}],
							"failed_shards":[{"reason":{"type":"query_shard_exception","reason":"failed to create query","caused_by":{"type":"illegal_argument_exception","reason":"Cannot search on field [content] since it is not indexed."}}}]
						}
					}`)),
				}, nil
			case request.Method == http.MethodGet && request.URL.Path == "/linkd-test-events/_mapping":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(strings.NewReader(`{
						"linkd-test-events-20261207":{"mappings":{"_meta":{"managed_by":"linkd","entity":"event","schema_version":3}}},
						"linkd-test-events-20261214-v4":{"mappings":{"_meta":{"managed_by":"linkd","entity":"event","schema_version":4}}}
					}`)),
				}, nil
			case request.Method == http.MethodPost && request.URL.Path == "/linkd-test-events-20261214-v4/_search":
				resp, _ := json.Marshal(map[string]any{
					"hits": map[string]any{
						"hits": []map[string]any{
							{"_index": "linkd-test-events-20261214-v4", "_id": documentID("tenant-1", ev.EventID), "_seq_no": 1, "_primary_term": 1, "_source": json.RawMessage(src), "sort": []any{now.UnixNano(), ev.EventID}},
						},
					},
				})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(resp)))}, nil
			default:
				t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
				return nil, nil
			}
		})
		repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		res, err := repo.SearchEventsV2(context.Background(), store.EventSearchV2Query{
			BKTenantID: "tenant-1",
			Query:      "CPU 过载",
			Limit:      10,
		})
		if err != nil {
			t.Fatalf("SearchEventsV2() error = %v", err)
		}
		if len(res.Items) != 1 || res.Items[0].Event.EventID != ev.EventID {
			t.Fatalf("unexpected items = %+v", res.Items)
		}
		if len(paths) != 3 {
			t.Fatalf("expected 3 requests (initial search, mapping, v4 retry), got %v", paths)
		}
	})

	t.Run("all_v3_returns_empty_without_400", func(t *testing.T) {
		transport := transportFunc(func(request *http.Request) (*http.Response, error) {
			switch {
			case request.Method == http.MethodPost && request.URL.Path == "/linkd-test-events/_search":
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body: io.NopCloser(strings.NewReader(`{
						"error":{
							"type":"search_phase_execution_exception",
							"reason":"all shards failed",
							"root_cause":[{"type":"query_shard_exception","reason":"failed to create query: Cannot search on field [content] since it is not indexed."}],
							"failed_shards":[{"reason":{"type":"query_shard_exception","reason":"failed to create query","caused_by":{"type":"illegal_argument_exception","reason":"Cannot search on field [content] since it is not indexed."}}}]
						}
					}`)),
				}, nil
			case request.Method == http.MethodGet && request.URL.Path == "/linkd-test-events/_mapping":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(strings.NewReader(`{
						"linkd-test-events-20261207":{"mappings":{"_meta":{"managed_by":"linkd","entity":"event","schema_version":3}}}
					}`)),
				}, nil
			default:
				t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
				return nil, nil
			}
		})
		repo, err := New(transport, mustStaticRouter(t), DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		res, err := repo.SearchEventsV2(context.Background(), store.EventSearchV2Query{
			BKTenantID: "tenant-1",
			Query:      "CPU 过载",
			Limit:      10,
		})
		if err != nil || len(res.Items) != 0 {
			t.Fatalf("expected empty result without error, got items=%d err=%v", len(res.Items), err)
		}
	})
}
