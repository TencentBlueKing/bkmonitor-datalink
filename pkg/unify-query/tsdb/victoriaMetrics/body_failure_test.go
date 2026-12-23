// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package victoriaMetrics

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
)

// The query engine answers 200 and states the failure in the body. The caller is answered 502 or 504 when the engine
// says VictoriaMetrics failed or ran out of time, and 400 when the query is what has to change, on every kind of read.
func TestFailureStatedInTheBodyAnswersWithItsBackendStatus(t *testing.T) {
	mock.Init()
	previousTransport := http.DefaultTransport
	transport := &http.Transport{}
	http.DefaultTransport = transport
	t.Cleanup(func() { transport.CloseIdleConnections(); http.DefaultTransport = previousTransport })

	start, end := time.Unix(0, 0), time.Unix(600, 0)
	query := &metadata.Query{VmRt: "2_rt", VmCondition: `__name__="a"`}
	// The text each read answers with, which the status must not change.
	text := map[string]string{
		"range": "查询异常 MESSAGE: DETAIL", "instant": "查询异常 MESSAGE: DETAIL", "series": "MESSAGE",
		"label names": "MESSAGE, DETAIL, q-1", "label values": "MESSAGE, DETAIL, q-1",
	}
	reads := map[string]func(context.Context, *Instance) error{
		"range": func(ctx context.Context, i *Instance) error {
			_, _, err := i.DirectQueryRange(ctx, "a", start, end, time.Minute)
			return err
		},
		"instant": func(ctx context.Context, i *Instance) error {
			_, err := i.DirectQuery(ctx, "a", end)
			return err
		},
		"series": func(ctx context.Context, i *Instance) error {
			_, err := i.QuerySeries(ctx, query, start, end)
			return err
		},
		"label names": func(ctx context.Context, i *Instance) error {
			_, err := i.QueryLabelNames(ctx, query, start, end)
			return err
		},
		"label values": func(ctx context.Context, i *Instance) error {
			_, err := i.DirectLabelValues(ctx, "ip", start, end, 10, labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "a"))
			return err
		},
	}
	for _, c := range []struct {
		name, code, message, detail string
		want                        int
	}{
		{"VM ran past its query time", "1532708", "VictoriaMetrics服务端连接超时",
			"timeout exceeded during query execution: 30.000 seconds (elapsed 32.002 seconds)", http.StatusGatewayTimeout},
		{"read timed out", "1532707", "VictoriaMetrics服务端读取超时", "Read timed out", http.StatusGatewayTimeout},
		{"connection broken off", "1532704", "VictoriaMetrics服务端连接异常中断", "unexpected end of stream on Connection", http.StatusBadGateway},
		{"not connected", "1532705", "VictoriaMetrics服务端连接异常", "Failed to connect to vm.example.test", http.StatusBadGateway},
		{"connection reset", "1532706", "VictoriaMetrics服务端拒绝连接", "Connection reset", http.StatusBadGateway},
		{"VM at its concurrency limit", "1532709", "VictoriaMetrics服务端并发请求数超限",
			"since -search.maxConcurrentRequests=16 concurrent requests are already executed", http.StatusBadGateway},
		{"engine read no answer from VM", "1532510", "VictoriaMetrics HTTP API 调用异常",
			"http client error. error decoding response body", http.StatusBadGateway},
		{"engine gave up on VM", "1532510", "VictoriaMetrics HTTP API 调用异常",
			"http client error. Request failed after 3 retries", http.StatusBadGateway},

		{"more than the engine reads of an answer", "1532510", "VictoriaMetrics HTTP API 调用异常",
			"http client error. Fetch data size exceeds maximum limit. Response body size exceeds 100 MB, current: 104857601 bytes", http.StatusBadRequest},
		{"an answer announced as more than the engine reads", "1532510", "VictoriaMetrics HTTP API 调用异常",
			"http client error. Fetch data size exceeds maximum limit. Content length exceeds 104857600 bytes", http.StatusBadRequest},
		{"VM refused the query", "1532510", "VictoriaMetrics HTTP API 调用异常",
			`error when executing query="a{b=\"http client error.\"}": too many points for the given start`, http.StatusBadRequest},
		{"a query named after a timeout ran past its query time", "1532708", "VictoriaMetrics服务端连接超时",
			`cannot evaluate "sum(http_timeout_total{ds=\"mplain\"})": timeout exceeded during query execution: 30.000 seconds`, http.StatusGatewayTimeout},
		{"a query named after a timeout was refused", "1532708", "VictoriaMetrics服务端连接超时",
			`error when executing query="histogram_count(http_timeout_total{ds=\"timeout\"})" for (time=1796175540000, step=300000): unsupported function "histogram_count"`,
			http.StatusBadRequest},
		{"a query quoting a reset connection was refused", "1532706", "VictoriaMetrics服务端拒绝连接",
			`error when executing query="histogram_count(ma{reason=\"Connection reset\"})" for (time=1796175540000, step=300000): unsupported function "histogram_count"`,
			http.StatusBadRequest},
		{"a refusal that names the series", "1532708", "VictoriaMetrics服务端连接超时",
			`duplicate time series on the right side of * on(ip): http_timeout_total{timeout="5"} and http_timeout_total{timeout="10"}`, http.StatusBadRequest},
		{"a refusal that names the matchers", "1532708", "VictoriaMetrics服务端连接超时",
			`cannot find series for {timeout!="5"}, {timeout=~"5.*"} and {timeout!~"6.*"}: unsupported function "histogram_count"`, http.StatusBadRequest},
		{"a code with no detail to confirm it", "1532708", "VictoriaMetrics服务端连接超时", "", http.StatusBadRequest},
		{"VM short of memory for the query", "1532702", "VictoriaMetrics服务端查询内存超限", "not enough memory for processing a", http.StatusBadRequest},
		{"too many series", "1532703", "VictoriaMetrics服务端series超限", "the number of matching timeseries exceeds", http.StatusBadRequest},
		{"a code the two engines disagree on", "1532016", "数据库连接超时", "connect timed out", http.StatusBadRequest},
		{"syntax", "1532020", "服务内部错误", "promql 语法检查失败", http.StatusBadRequest},
		{"no storage", "1532007", "该存储不支持查询", "未配置 vm 存储入库", http.StatusBadRequest},
	} {
		for read, call := range reads {
			t.Run(c.name+"/"+read, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprintf(w, `{"result":false,"code":%q,"message":%q,"data":null,"errors":{"error":%q,"query_id":"q-1"}}`,
						c.code, c.message, c.detail)
				}))
				defer server.Close()
				ctx := metadata.InitHashID(context.Background())
				metadata.SetExpand(ctx, &metadata.VmExpand{ResultTableList: []string{"2_rt"}, MetricFilterCondition: map[string]string{"a": `__name__="a"`}})
				err := call(ctx, &Instance{url: server.URL, timeout: 5 * time.Second, curl: &curl.HttpCurl{}})
				require.Error(t, err)
				detail := c.detail
				if strings.Contains(detail, "Response body size exceeds") && (read == "range" || read == "instant") {
					// Callers of these two that split an oversized read recognize it by its type, which says so first.
					detail = "backend response exceeds its maximum size: " + detail
				}
				require.Equal(t, strings.NewReplacer("MESSAGE", c.message, "DETAIL", detail).Replace(text[read]), err.Error())
				require.Equal(t, c.want, metadata.FailureStatus(err), err.Error())
			})
		}
	}
}
