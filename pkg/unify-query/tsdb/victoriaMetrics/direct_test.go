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
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/consul/api"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/bkapi"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/consul"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

func loadVMDirect(t *testing.T, configs ...string) {
	t.Helper()
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	c := redis.NewStorageClient(nil, "test")
	stores := map[string]any{}
	for j, config := range configs {
		rows, err := c.FormatStorageInfo([]string{fmt.Sprintf("%s:%d", c.GetStoragePath(), j)}, func(string) (string, error) { return config, nil })
		require.NoError(t, err)
		for id, s := range rows {
			stores[id] = s
		}
	}
	require.NoError(t, tsdb.ReloadTsDBStorage(ctx, stores, &tsdb.Options{}))
	t.Cleanup(func() { require.NoError(t, tsdb.ReloadTsDBStorage(ctx, nil, &tsdb.Options{})) })
}

func TestVMDirectRouting(t *testing.T) {
	t.Setenv("VM_HISTORY_START_THRESHOLD", "")
	loadVMDirect(t,
		`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"t","storage_name":"x","bk_biz_id":2}}`,
		`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"t","storage_name":"y","bk_biz_id":100}}`,
		`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"t","storage_name":"z","bk_biz_id":null}}`)
	expand := &metadata.VmExpand{RtDetailList: map[string]metadata.RtDetail{"a": {StorageName: "x"}, "b": {StorageName: "y"}, "c": {StorageName: "z"}}}
	d := vmDSL{Tables: []string{"c", "a", "b"}}
	require.Equal(t, "y", d.storage("t", expand).VMQuery.StorageName)
	d.Biz = "2"
	require.Equal(t, "x", d.storage("t", expand).VMQuery.StorageName)
	d.Cluster = "z"
	require.Equal(t, "z", d.storage("t", expand).VMQuery.StorageName)
	require.Nil(t, d.storage("other", expand))
	q := &redis.VMQuery{SelectHost: "s", CommonSelectHost: "c", HistorySelectHost: "h", StrategySelectHost: "r"}
	require.Equal(t, "s", d.host(q, "", 90000))
	require.Equal(t, "r", d.host(q, "STRATEGY:k", 90000))
	d.Params = map[string]any{"start": float64(3600)}
	require.Equal(t, "r", d.host(q, "strategy:k", 90000))
	require.Equal(t, "h", d.host(q, "strategy:k", 90001))
	d.Cluster = ""
	require.Equal(t, "c", d.host(q, "", 90000))
	q.CommonSelectHost = ""
	require.Equal(t, "s", d.host(q, "", 90000))
}

func TestVMDirectHistoryThreshold(t *testing.T) {
	q := &redis.VMQuery{CommonSelectHost: "common", StrategySelectHost: "strategy", HistorySelectHost: "history"}
	d := vmDSL{Params: map[string]any{"start": float64(1000)}}
	for _, tc := range []struct {
		value   string
		seconds int64
	}{{"", 86400}, {"invalid", 86400}, {"7200", 7200}, {"0", 0}} {
		t.Setenv("VM_HISTORY_START_THRESHOLD", tc.value)
		boundary := 1000 + tc.seconds
		require.Equal(t, "common", d.host(q, "", boundary))
		require.Equal(t, "strategy", d.host(q, "STRATEGY:x", boundary))
		require.Equal(t, "history", d.host(q, "strategy:x", boundary+1))
	}
}

func TestVMDirectRewrite(t *testing.T) {
	d := vmDSL{Tables: []string{"a", "b"}, Conditions: map[string]string{"ref": `__name__="cpu",result_table_id="a",pod=~"x" or __name__="mem",result_table_id="b",pod!~"^y"`}, NativeOr: true, Influx: true}
	got, ok := d.rewrite(`sum(rate(ref[5m])) by (ref) + {__name__="ref"}`)
	require.True(t, ok)
	require.Equal(t, 2, strings.Count(got, `result_table_id="b"`), got)
	require.Contains(t, got, `pod=~".*(x).*"`)
	require.Contains(t, got, `pod!~"(^y).*"`)
	require.Contains(t, got, "by(ref)")
	for _, input := range []string{"ref+other", `{result_table_id="c"}`, `{result_table_id="a" or pod="x"}`} {
		_, ok = d.rewrite(input)
		require.False(t, ok)
	}
}

func useVMTestTransport(t *testing.T) {
	t.Helper()
	previousTransport := http.DefaultTransport
	transport := &http.Transport{}
	http.DefaultTransport = transport
	t.Cleanup(func() { transport.CloseIdleConnections(); http.DefaultTransport = previousTransport })
}

func TestVMDirectTenantRouting(t *testing.T) {
	mock.Init()
	useVMTestTransport(t)
	oldMulti := viper.GetBool(config.MultiTenantModeConfigPath)
	oldDirect := viper.GetBool(metadata.VMDirectQueryConfigPath)
	t.Cleanup(func() {
		viper.Set(config.MultiTenantModeConfigPath, oldMulti)
		viper.Set(metadata.VMDirectQueryConfigPath, oldDirect)
		bkapi.LoadConfig()
	})
	disabled := false
	for _, tc := range []struct {
		name            string
		multi           bool
		tenant, cluster string
		enabled         bool
		override        *bool
		wantBKHeader    string // 空值表示命中 VM
	}{
		{"single direct", false, "system", "x", true, nil, ""},
		{"default off", false, "system", "x", false, nil, "default"},
		{"request off", false, "system", "x", true, &disabled, "default"},
		{"missing cluster", false, "system", "missing", true, nil, "default"},
		{"multi direct", true, "system", "x", true, nil, ""},
		{"other tenant", true, "other", "x", true, nil, "other"},
		{"multi missing cluster", true, "system", "missing", true, nil, "system"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set(config.MultiTenantModeConfigPath, tc.multi)
			viper.Set(metadata.VMDirectQueryConfigPath, tc.enabled)
			bkapi.LoadConfig()
			sql, err := json.Marshal(vmDSL{API: APIQuery, Cluster: tc.cluster, Tables: []string{"rt"}, Params: map[string]any{"query": `{result_table_id="rt"}`}})
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const body = `{"status":"success","data":{"resultType":"vector","result":[]}}`
				if r.URL.Path == "/bk" {
					assert.NotEmpty(t, tc.wantBKHeader)
					assert.Equal(t, tc.wantBKHeader, r.Header.Get(metadata.TenantIDHeader))
					var params map[string]string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&params))
					assert.Equal(t, string(sql), params["sql"])
					assert.Equal(t, PreferStorage, params["prefer_storage"])
					fmt.Fprint(w, `{"result":true,"code":"00","data":{"list":[`+body+"]}}")
					return
				}
				assert.Empty(t, tc.wantBKHeader)
				assert.Equal(t, "/select/0/prometheus/api/v1/query", r.URL.Path)
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			port := server.Listener.Addr().(*net.TCPAddr).Port
			loadVMDirect(t, fmt.Sprintf(`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"system","storage_name":"x","select_host":"127.0.0.1","select_port":%d}}`, port))
			i := &Instance{url: server.URL + "/bk", curl: &curl.HttpCurl{}, timeout: time.Second}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{TenantID: tc.tenant})
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{VMDirectQuery: tc.override})
			ctx, span := trace.NewSpan(ctx, "tenant-routing")
			var resp VmResponse
			err = i.vmQuery(ctx, string(sql), &resp, span)
			span.End(&err)
			require.NoError(t, err)
			require.Equal(t, tc.wantBKHeader == "", resp.direct)
		})
	}
}

func TestVMDirectComparison(t *testing.T) {
	var native, gateway atomic.Int32
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := ""
		legacy := r.URL.Path == "/bk"
		if legacy {
			gateway.Add(1)
			var params map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&params))
			var d vmDSL
			assert.NoError(t, json.Unmarshal([]byte(params["sql"]), &d))
			api = d.API
		} else {
			native.Add(1)
			assert.Equal(t, "POST", r.Method)
			assert.Empty(t, r.Header.Get(Authorization))
			_, _, basic := r.BasicAuth()
			assert.True(t, basic)
			assert.NoError(t, r.ParseForm())
			api = strings.TrimPrefix(r.URL.Path, "/select/0/prometheus/api/v1/")
			if api == "label/pod/values" || strings.HasSuffix(r.URL.EscapedPath(), "/label/pod%2Fname/values") {
				api = APILabelValues
			}
			expr := r.FormValue("query") + r.FormValue("match[]")
			assert.Contains(t, expr, `result_table_id="rt"`)
			assert.Contains(t, expr, `pod="p"`)
			if api == APIQueryRange && !strings.Contains(expr, "count") {
				assert.Equal(t, "1", r.FormValue("nocache"))
				assert.Equal(t, "120", r.FormValue("step"))
			}
			switch mode.Load() {
			case 1:
				http.Error(w, "-search.maxSamplesPerQuery", 422)
				return
			case 3:
				fmt.Fprint(w, `{"status":"success","isPartial":false,"data":{"resultType":"vector","result":[]}}`)
				return
			case 2:
				fmt.Fprint(w, `{"status":"error","error":"failed"}`)
				return
			}
		}
		data := map[string]string{
			APIQuery:      `{"resultType":"vector","result":[{"metric":{"pod":"p"},"value":[1000,"3"]}]}`,
			APIQueryRange: `{"resultType":"matrix","result":[{"metric":{"pod":"p"},"values":[[1000,"3"]]}]}`,
			APISeries:     `[{"pod":"p"}]`, APILabelNames: `["pod"]`, APILabelValues: `["p"]`,
		}[api]
		assert.NotEmpty(t, data)
		body := `{"status":"success","isPartial":true,"data":` + data + "}"
		if legacy {
			body = `{"result":true,"code":"00","data":{"list":[` + body + "]}}"
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	mock.Init()
	useVMTestTransport(t)
	loadVMDirect(t, fmt.Sprintf(`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"t","storage_name":"x","select_host":"127.0.0.1","select_port":%d}}`, port))
	original := viper.GetBool(metadata.VMDirectQueryConfigPath)
	t.Cleanup(func() { viper.Set(metadata.VMDirectQueryConfigPath, original) })
	viper.Set(metadata.VMDirectQueryConfigPath, true)
	i := &Instance{url: server.URL + "/bk", curl: &curl.HttpCurl{}, timeout: time.Second, useNativeOr: true}
	q := &metadata.Query{VmRt: "rt", StorageName: "x", VmCondition: `result_table_id="rt",__name__="cpu",pod="p"`}
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{TenantID: "t"})
	metadata.SetExpand(ctx, q.VMExpand())
	start, end := time.Unix(1001, 0), time.Unix(2000, 0)
	run := func(ctx context.Context) []any {
		v, p, err := i.DirectQueryWithPartial(ctx, "a", end)
		require.NoError(t, err)
		require.True(t, p)
		require.Len(t, v, 1)
		m, p, err := i.DirectQueryRange(ctx, "a", start, end, 120*time.Second)
		require.NoError(t, err)
		require.True(t, p)
		require.Len(t, m, 1)
		s, err := i.QuerySeries(ctx, q, start, end)
		require.NoError(t, err)
		n, err := i.QueryLabelNames(ctx, q, start, end)
		require.NoError(t, err)
		l, err := i.QueryLabelValues(ctx, q, "pod", start, end)
		require.NoError(t, err)
		b, err := i.QueryLabelValues(ctx, q, "pod", start, end.Add(24*time.Hour))
		require.NoError(t, err)
		names, err := i.DirectLabelNames(ctx, start, end, labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "a"))
		require.NoError(t, err)
		require.Equal(t, n, names)
		return []any{v, m, s, n, l, b, names}
	}
	disabled := false
	want := run(metadata.WithQueryFlags(ctx, metadata.QueryFlags{VMDirectQuery: &disabled}))
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{})
	require.Equal(t, want, run(ctx))
	require.Empty(t, metadata.GetStorageCoverageReasons(ctx))
	require.EqualValues(t, 7, native.Load())
	mode.Store(1)
	_, err := i.QueryLabelValues(ctx, q, "pod", start, end)
	require.ErrorAs(t, err, new(*metadata.BackendSampleLimitError))
	require.EqualValues(t, 8, native.Load())
	mode.Store(2)
	_, err = i.DirectQuery(ctx, "a", end)
	require.ErrorAs(t, err, new(*metadata.BackendBodyError))
	_, err = i.DirectQuery(metadata.WithBackendResponseLimit(ctx, 2), "a", end)
	require.ErrorAs(t, err, new(*curl.ResponseBodyLimitError))
	require.EqualValues(t, 7, gateway.Load())
	mode.Store(3)
	_, partial, err := i.DirectQueryWithPartial(ctx, "a", end)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, metadata.GetStorageCoverageReasons(ctx))
	require.EqualValues(t, 11, native.Load())
	mode.Store(0)
	for _, tc := range []struct {
		name   string
		label  any
		direct bool
	}{
		{"missing", nil, false},
		{"empty", "", false},
		{"number", 42, false},
		{"escaped", "pod/name", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{"match[]": `{result_table_id="rt",pod="p"}`}
			if tc.label != nil {
				params["label"] = tc.label
			}
			sql, err := json.Marshal(vmDSL{API: APILabelValues, Cluster: "x", Tables: []string{"rt"}, Params: params})
			require.NoError(t, err)
			beforeVM, beforeBK := native.Load(), gateway.Load()
			ctx, span := trace.NewSpan(ctx, "label-values")
			err = i.vmQuery(ctx, string(sql), &VmLableValuesResponse{}, span)
			span.End(&err)
			require.NoError(t, err)
			if tc.direct {
				require.Equal(t, beforeVM+1, native.Load())
				require.Equal(t, beforeBK, gateway.Load())
			} else {
				require.Equal(t, beforeVM, native.Load())
				require.Equal(t, beforeBK+1, gateway.Load())
			}
		})
	}
	loadVMDirect(t, `{"type":"victoria_metrics"}`)
	_, partial, err = i.DirectQueryWithPartial(ctx, "a", end)
	require.NoError(t, err)
	require.True(t, partial)
	require.EqualValues(t, 11, gateway.Load())
}

func TestVMDirectCoverageByHost(t *testing.T) {
	t.Setenv("VM_HISTORY_START_THRESHOLD", "7200")
	original := viper.GetBool(metadata.VMDirectQueryConfigPath)
	t.Cleanup(func() { viper.Set(metadata.VMDirectQueryConfigPath, original) })
	viper.Set(metadata.VMDirectQueryConfigPath, true)
	var calls atomic.Int32
	var nativePartial atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		resultType := "vector"
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			resultType = "matrix"
		}
		fmt.Fprintf(w, `{"status":"success","isPartial":%t,"data":{"resultType":%q,"result":[]}}`, nativePartial.Load(), resultType)
	}))
	defer server.Close()
	old := directClient.Transport
	directClient.Transport = server.Client().Transport
	t.Cleanup(func() { directClient.Transport = old })
	port := server.Listener.Addr().(*net.TCPAddr).Port
	i := &Instance{useNativeOr: true, timeout: time.Second}
	enabled := true
	for _, tc := range []struct {
		name, coverage   string
		partial, missing bool
	}{
		{"complete", `{"127.0.0.1":["x","y"]}`, false, false},
		{"missing", `{"127.0.0.1":["y"]}`, false, true},
		{"partial-and-missing", `{"127.0.0.1":["y"]}`, true, true},
		{"other-host", `{"unused":["y"]}`, false, false},
		{"empty", `{"127.0.0.1":[]}`, false, false},
		{"unknown-partial", `null`, true, false},
		{"decode-failure", `{"127.0.0.1":["y",42]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loadVMDirect(t, fmt.Sprintf(`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"t","storage_name":"x","select_host":"unused","strategy_select_host":"127.0.0.1","history_select_host":"127.0.0.1","select_port":%d,"coverage_by_host":%s}}`, port, tc.coverage),
				`{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"other","storage_name":"x","coverage_by_host":{"127.0.0.1":["other"]}}}`)
			nativePartial.Store(tc.partial)
			q := &metadata.Query{VmRt: "rt", StorageName: "x", VmCondition: `result_table_id="rt",__name__="cpu"`}
			for _, instant := range []bool{true, false} {
				ctx := metadata.WithQueryFlags(metadata.InitHashID(context.Background()), metadata.QueryFlags{VMDirectQuery: &enabled})
				metadata.SetUser(ctx, &metadata.User{TenantID: "t", Key: "strategy:test"})
				metadata.SetExpand(ctx, q.VMExpand())
				end := time.Unix(1700000000, 0)
				var partial bool
				var err error
				before := calls.Load()
				if instant {
					_, partial, err = i.DirectQueryWithPartial(ctx, "a", end)
				} else {
					_, partial, err = i.DirectQueryRange(ctx, "a", end.Add(-time.Minute), end, time.Minute)
				}
				require.NoError(t, err)
				require.Equal(t, before+1, calls.Load())
				require.Equal(t, tc.partial, partial)
				require.Nil(t, metadata.GetStatus(ctx))
				if tc.missing {
					require.Equal(t, []string{"vm_storage_coverage_mismatch:x"}, metadata.GetStorageCoverageReasons(ctx))
				} else {
					require.Empty(t, metadata.GetStorageCoverageReasons(ctx))
				}
			}
		})
	}
}

func TestVMDirectConsulReload(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	reload := func(configs ...string) {
		t.Helper()
		var pairs api.KVPairs
		for i, config := range configs {
			pairs = append(pairs, &api.KVPair{Key: fmt.Sprintf("%s/%d", consul.GetStoragePath(), i), Value: []byte(config)})
		}
		rows, err := consul.FormatStorageInfo(pairs)
		require.NoError(t, err)
		stores := map[string]any{}
		for id, row := range rows {
			stores[id] = row
		}
		require.NoError(t, tsdb.ReloadTsDBStorage(ctx, stores, &tsdb.Options{}))
	}
	t.Cleanup(func() { reload() })
	const first = `{"type":"victoria_metrics","address":"http://write.invalid:8480","username":"reader","password":"example","vm_query":{"bk_tenant_id":"a","storage_name":"shared","select_host":"read.invalid","select_port":8481,"coverage_by_host":{"read.invalid":["shared"]}}}`
	const second = `{"type":"victoria_metrics","vm_query":{"bk_tenant_id":"b","storage_name":"shared","select_host":"other.invalid","coverage_by_host":false}}`
	d := vmDSL{Cluster: "shared"}
	reload(first, second)
	a := d.storage("a", nil)
	require.NotNil(t, a)
	require.Equal(t, "reader", a.Username)
	require.Equal(t, "example", a.Password)
	require.Equal(t, 8481, a.VMQuery.SelectPort)
	require.Equal(t, []string{"shared"}, a.VMQuery.CoverageByHost["read.invalid"])
	require.Equal(t, "other.invalid", d.storage("b", nil).VMQuery.SelectHost)
	require.Nil(t, d.storage("b", nil).VMQuery.CoverageByHost)
	old := tsdb.StorageMapHash()
	reload(strings.ReplaceAll(first, "read.invalid", "new.invalid"), second)
	require.NotEqual(t, old, tsdb.StorageMapHash())
	require.Equal(t, "new.invalid", d.storage("a", nil).VMQuery.SelectHost)
	reload(`{"type":"victoria_metrics","address":"http://write.invalid:8480","username":"","password":""}`)
	require.Nil(t, d.storage("a", nil))
	require.Nil(t, d.storage("b", nil))
}
