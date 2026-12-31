// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Which failed queries a later read may answer, by what the provider or the
// connection really did (018 section 8). The Elasticsearch texts are in the
// form unify-query writes them (tsdb/elasticsearch/error_wrapper.go).
func TestWhichFailedQueriesALaterReadMayAnswer(t *testing.T) {
	failure := func(text string) string {
		body, err := json.Marshal(map[string]string{"trace_id": rejectionTraceID, "error": text})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	timedOut := "Elasticsearch error from http://192.0.2.1:9200: [receive_timeout_transport_exception] [node-3][192.0.2.7:9300][indices:data/read/search[phase/query]] request_id [1] timed out after [30001ms]"
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   bool
		reason string
	}{
		{"504", http.StatusGatewayTimeout, failure("timeout"), true, contract.ReasonQueryTimeout},
		{"408", http.StatusRequestTimeout, failure("timeout"), true, contract.ReasonQueryTimeout},
		{"429", http.StatusTooManyRequests, failure("slow down"), true, contract.ReasonQueryUnavailable},
		{"500", http.StatusInternalServerError, failure("panic"), true, contract.ReasonQueryUnavailable},
		{"502", http.StatusBadGateway, "<html>bad gateway</html>", true, contract.ReasonQueryUnavailable},
		{"503", http.StatusServiceUnavailable, "", true, contract.ReasonQueryUnavailable},
		{"an Elasticsearch timeout answered 400", http.StatusBadRequest, failure(timedOut), true, contract.ReasonQueryRejected},
		{"the same in one of its shards", http.StatusBadRequest, failure("Elasticsearch error: shard failures: [receive_timeout_transport_exception] timed out"), true, contract.ReasonQueryRejected},
		{"the same words under another status", http.StatusUnprocessableEntity, failure(timedOut), false, contract.ReasonQueryRejected},
		{"a refusal that quotes a query with the word in it", http.StatusBadRequest,
			failure(`Elasticsearch error: [parsing_exception] unknown query log: "receive_timeout_transport_exception"`), false, contract.ReasonQueryRejected},
		{"too many buckets", http.StatusBadRequest, failure("Elasticsearch error: [too_many_buckets_exception] Trying to create too many buckets"), false, contract.ReasonQueryRejected},
		{"a parse error", http.StatusBadRequest, failure("1:41: parse error: unexpected identifier"), false, contract.ReasonQueryRejected},
		{"past the sample limit", http.StatusUnprocessableEntity, failure("cannot select more than -search.maxSamplesPerQuery=1000000000 samples"), false, contract.ReasonQueryRejected},
		{"403", http.StatusForbidden, failure("no permission"), false, contract.ReasonQueryRejected},
		{"404", http.StatusNotFound, failure("no route"), false, contract.ReasonQueryRejected},
		{"a whole answer that says the table does not route", http.StatusOK,
			`{"series":[],"status":{"code":"SPACE_TABLE_ID_FIELD_IS_NOT_EXISTS","message":"x"},"is_partial":false}`, false, contract.ReasonQueryTargetMissing},
		{"a whole answer that says it failed another way", http.StatusOK,
			`{"series":[],"status":{"code":"QUERY_RAW_NOT_SUPPORTED","message":"x"},"is_partial":false}`, false, contract.ReasonQueryUnavailable},
		{"a whole answer without its completeness", http.StatusOK, `{"series":[]}`, false, contract.ReasonQueryUnavailable},
	} {
		client, _ := headerServer(t, test.status, test.body)
		completion, err := client.Execute(context.Background(), apmAttempt(t), &collectingSink{})
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		attempt := completion.RouteFacts.Attempts[0]
		if completion.Completeness != execution.CompletenessUnavailable || string(attempt.ReasonCode) != test.reason {
			t.Fatalf("%s: completed %s for %s, want UNAVAILABLE for %s", test.name, completion.Completeness, attempt.ReasonCode, test.reason)
		}
		if got := execution.TransientAttempt(attempt); got != test.want {
			t.Errorf("%s: a later read may answer it = %t, want %t (%+v)", test.name, got, test.want, attempt)
		}
	}
}

// The same of a query that got no answer, or one that broke off.
func TestAQueryWhoseConnectionFailedMayBeAnsweredLater(t *testing.T) {
	drop := func(answer func(http.ResponseWriter)) *Client {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			answer(writer)
			connection, _, err := writer.(http.Hijacker).Hijack()
			if err == nil {
				_ = connection.Close()
			}
		}))
		t.Cleanup(server.Close)
		client, err := NewClient(server.URL, "alarmd", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	completion, err := drop(func(http.ResponseWriter) {}).Execute(context.Background(), apmAttempt(t), &collectingSink{})
	if err != nil || !execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
		t.Fatalf("a connection closed before its answer: %+v (%v), want one a later read may answer", completion.RouteFacts.Attempts, err)
	}
	_, err = drop(func(writer http.ResponseWriter) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Content-Length", "4096")
		_, _ = writer.Write([]byte(`{"series":[`))
		writer.(http.Flusher).Flush()
	}).Execute(context.Background(), apmAttempt(t), &collectingSink{})
	if err == nil || !execution.TransientFailure(err) {
		t.Fatalf("an answer that broke off: %v, want an error a later read may answer", err)
	}
	client, _ := headerServer(t, http.StatusOK, `{"series":[{"name":`+"\x01"+`}]}`)
	if _, err = client.Execute(context.Background(), apmAttempt(t), &collectingSink{}); err == nil || execution.TransientFailure(err) {
		t.Fatalf("an answer that does not decode: %v, want an error asking again does not mend", err)
	}
	if execution.TransientFailure(nil) || execution.TransientFailure(errors.New("other")) {
		t.Fatal("an error that is no query's was taken for one")
	}
}
