// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearch

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"syscall"
	"testing"

	elastic "github.com/olivere/elastic/v7"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// An Elasticsearch failure keeps what it was in the error, so the failed
// response is classified by ES's own status or the transport error, with the
// message text unchanged.
func TestAnElasticsearchFailureKeepsItsStatus(t *testing.T) {
	refused := &url.Error{Op: "Post", URL: "http://es.example.test:9200/_search",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	cases := map[string]struct {
		err  error
		res  *elastic.SearchResult
		want int
	}{
		"ES answers 503":                {err: &elastic.Error{Status: http.StatusServiceUnavailable}, want: http.StatusBadGateway},
		"ES answers 500 in body":        {res: &elastic.SearchResult{Status: http.StatusInternalServerError, Error: &elastic.ErrorDetails{Type: "exception"}}, want: http.StatusBadGateway},
		"ES refuses this service (403)": {err: &elastic.Error{Status: http.StatusForbidden}, want: http.StatusBadGateway},
		"ES answers 400":                {err: &elastic.Error{Status: http.StatusBadRequest, Details: &elastic.ErrorDetails{Type: "parsing_exception"}}, want: http.StatusBadRequest},
		"ES cannot be reached":          {err: refused, want: http.StatusBadGateway},
		// A bucket limit is the query asking too much, whatever status ES
		// gives it: retried as it is it fails the same way.
		"too many buckets, reported as 503": {err: &elastic.Error{Status: http.StatusServiceUnavailable, Details: &elastic.ErrorDetails{
			Type: "search_phase_execution_exception", CausedBy: map[string]interface{}{"type": "too_many_buckets_exception"}}}, want: http.StatusBadRequest},
		"too many buckets, deeper in the cause chain": {err: &elastic.Error{Status: http.StatusServiceUnavailable, Details: &elastic.ErrorDetails{
			Type: "search_phase_execution_exception", CausedBy: map[string]interface{}{"type": "exception",
				"caused_by": map[string]interface{}{"type": "too_many_buckets_exception"}}}}, want: http.StatusBadRequest},
		"too many buckets, as a root cause": {err: &elastic.Error{Status: http.StatusServiceUnavailable, Details: &elastic.ErrorDetails{
			Type: "search_phase_execution_exception", RootCause: []*elastic.ErrorDetails{{Type: "too_many_buckets_exception"}}}}, want: http.StatusBadRequest},
		"too many buckets in the body": {res: &elastic.SearchResult{Status: http.StatusServiceUnavailable, Error: &elastic.ErrorDetails{
			Type: "too_many_buckets_exception"}}, want: http.StatusBadRequest},
		"another 503 cause stays the backend's": {err: &elastic.Error{Status: http.StatusServiceUnavailable, Details: &elastic.ErrorDetails{
			Type: "search_phase_execution_exception", CausedBy: map[string]interface{}{"type": "node_not_connected_exception"}}}, want: http.StatusBadGateway},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := handleESError(t.Context(), "http://es.example.test:9200", c.err, c.res)
			require.Error(t, got)
			require.Equal(t, c.want, metadata.FailureStatus(got), got.Error())
		})
	}
}

// ES answers 200 when only some shards failed, or the search timed out, and
// states it in the body. Whether that is ES failing or the query being wrong
// is read from the type of each failed shard, on a search and on a batch member.
func TestAnIncompleteSearchIsClassifiedByItsShardFailures(t *testing.T) {
	typed := func(kind string) *elastic.ShardOperationFailedException {
		return &elastic.ShardOperationFailedException{Index: "es_index", Reason: map[string]any{"type": kind, "reason": "stated"}}
	}
	shards := func(failures ...*elastic.ShardOperationFailedException) *elastic.SearchResult {
		return &elastic.SearchResult{Shards: &elastic.ShardsInfo{Total: 9, Successful: 9 - len(failures), Failed: len(failures), Failures: failures}}
	}
	timedOut := shards(typed("node_not_connected_exception"))
	timedOut.TimedOut = true
	cases := map[string]struct {
		res  *elastic.SearchResult
		want int
	}{
		"a shard request timed out":  {shards(typed("receive_timeout_transport_exception")), http.StatusGatewayTimeout},
		"a node is gone":             {shards(typed("node_not_connected_exception")), http.StatusBadGateway},
		"the search queue is full":   {shards(typed("es_rejected_execution_exception")), http.StatusBadGateway},
		"a timeout beside a refusal": {shards(typed("es_rejected_execution_exception"), typed("receive_timeout_transport_exception")), http.StatusGatewayTimeout},
		"a refusal beside a timeout": {shards(typed("receive_timeout_transport_exception"), typed("es_rejected_execution_exception")), http.StatusGatewayTimeout},
		"wrapped in another exception": {shards(&elastic.ShardOperationFailedException{Reason: map[string]any{"type": "transport_exception",
			"caused_by": map[string]any{"type": "circuit_breaking_exception"}}}), http.StatusBadGateway},
		"the search itself timed out": {timedOut, http.StatusGatewayTimeout},
		// Retried as it is, each of these fails the same way.
		"the query is wrong":             {shards(typed("query_shard_exception")), http.StatusBadRequest},
		"too many buckets":               {shards(typed("too_many_buckets_exception")), http.StatusBadRequest},
		"a wrong query beside a timeout": {shards(typed("receive_timeout_transport_exception"), typed("query_shard_exception")), http.StatusBadRequest},
		"a failure without a reason":     {shards(&elastic.ShardOperationFailedException{Index: "es_index"}), http.StatusBadRequest},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := handleESError(t.Context(), "", nil, c.res)
			require.Error(t, got)
			require.Equal(t, c.want, metadata.FailureStatus(got), got.Error())
			member := rawBatchChildError(c.res)
			require.EqualError(t, member, "elasticsearch raw batch child failed (type=shard_failure)")
			require.Equal(t, c.want, metadata.FailureStatus(member))
		})
	}
	require.NoError(t, handleESError(t.Context(), "", nil, shards()))
}

// A failure fetching an index's mapping is ES's too: answering 503 there is
// the backend's, the same as on a search.
func TestAMappingFetchFailureKeepsItsStatus(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusServiceUnavailable: http.StatusBadGateway,
		http.StatusForbidden:          http.StatusBadGateway,
		http.StatusBadRequest:         http.StatusBadRequest,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"type":"exception","reason":"failing"},"status":` + strconv.Itoa(status) + `}`))
			}))
			defer server.Close()
			// Its own transport: other tests in this package put httpmock on the default one.
			client, err := elastic.NewClient(elastic.SetURL(server.URL), elastic.SetSniff(false), elastic.SetHealthcheck(false),
				elastic.SetHttpClient(&http.Client{Transport: &http.Transport{}}))
			require.NoError(t, err)
			ctx, span := trace.NewSpan(t.Context(), "mapping-fetch-failure")
			_, got := resolveIndexMetadataSnapshot(ctx, span, client, "es_index")
			require.Error(t, got)
			require.Equal(t, want, metadata.FailureStatus(got), got.Error())
		})
	}
}

// 查询前先探测 ES 支持哪种时间分桶写法；探测时 ES 自己失败，同样是后端失败，不是查询的问题。
func TestDateHistogramProbeFailureKeepsItsStatus(t *testing.T) {
	const incomplete = `{"took":1,"timed_out":false,"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"shard":0,` +
		`"index":"es_index","reason":{"type":"receive_timeout_transport_exception","reason":"timed out"}}]},"hits":{"hits":[]}}`
	for name, c := range map[string]struct {
		root, probe int
		body        string
		want        int
	}{
		"version is unavailable":         {root: http.StatusServiceUnavailable, want: http.StatusBadGateway},
		"probe is unavailable":           {root: http.StatusForbidden, probe: http.StatusServiceUnavailable, body: `{}`, want: http.StatusBadGateway},
		"a shard of the probe timed out": {root: http.StatusForbidden, probe: http.StatusOK, body: incomplete, want: http.StatusGatewayTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/" {
					w.WriteHeader(c.root)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				w.WriteHeader(c.probe)
				_, _ = w.Write([]byte(c.body))
			}))
			defer server.Close()
			instance := rawBatchInstance(t, Connect{Address: server.URL})
			_, err := instance.serverVersion(t.Context())
			if c.root == http.StatusForbidden {
				_, err = instance.probeDateHistogramInterval(t.Context(), []string{"es_index"}, "time")
			}
			require.Error(t, err)
			require.Equal(t, c.want, metadata.FailureStatus(err), err.Error())
		})
	}
}
