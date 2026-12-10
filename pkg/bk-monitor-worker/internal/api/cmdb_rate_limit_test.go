// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-apigateway-sdks/core/define"
	"github.com/stretchr/testify/require"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/api/cmdb"
)

func TestCMDBClientsShareSendRateLimit(t *testing.T) {
	// Use a single initial token. A request from another tenant with a
	// short deadline must fail before reaching the HTTP server.
	qps, burst, timeout := cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout
	gatewayURL, legacyURL := cfg.BkApiCmdbApiGatewayUrl, cfg.BkApiUrl
	t.Cleanup(func() {
		cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout = qps, burst, timeout
		cfg.BkApiCmdbApiGatewayUrl, cfg.BkApiUrl = gatewayURL, legacyURL
		delete(cmdbApiClients, "tenant-gateway")
		delete(cmdbApiClients, "tenant-legacy")
	})
	cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout = 1, 1, 1
	t.Setenv("BK_ADMIN_USERNAME", "")
	received := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("X-Bk-Tenant-Id") + " " + r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]bool{"result": true})
	}))
	defer server.Close()

	cfg.BkApiCmdbApiGatewayUrl = server.URL
	gateway, err := GetCmdbApi("tenant-gateway")
	require.NoError(t, err)
	cfg.BkApiCmdbApiGatewayUrl = ""
	cfg.BkApiUrl = server.URL
	legacy, err := GetCmdbApi("tenant-legacy")
	require.NoError(t, err)

	var result struct{ Result bool }
	_, err = gateway.ResourceWatch().SetPathParams(map[string]string{"bk_resource": "host"}).SetResult(&result).Request()
	require.NoError(t, err)
	require.True(t, result.Result)
	require.Equal(t, "tenant-gateway /api/v3/event/watch/resource/host", <-received)

	for _, start := range []int{0, 500} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err = legacy.ListServiceInstanceDetail().SetContext(ctx).SetBody(map[string]any{"page": map[string]int{"start": start}}).Request()
		cancel()
		require.ErrorContains(t, err, "wait for CMDB request rate limit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = legacy.SearchBusiness().SetContext(ctx).Request()
	require.Error(t, err)
	require.Empty(t, received)

	// Only one of the two callers can acquire the next token within the
	// configured wait timeout, even though they use different clients.
	errs := make(chan error, 2)
	for _, client := range []*cmdb.Client{gateway, legacy} {
		go func() {
			_, err := client.SearchBusiness().Request()
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first == nil {
		first, second = second, first
	}
	require.ErrorContains(t, first, "wait for CMDB request rate limit")
	require.NoError(t, second)
	require.Contains(t, []string{"tenant-legacy /api/c/compapi/v2/cc/search_business", "tenant-gateway /api/v3/biz/search/0"}, <-received)
	require.Empty(t, received)
}

func TestBatchApiRequestConcurrentPageErrorsNoRace(t *testing.T) {
	qps, burst, timeout := cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout
	gatewayURL, legacyURL := cfg.BkApiCmdbApiGatewayUrl, cfg.BkApiUrl
	t.Cleanup(func() {
		cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout = qps, burst, timeout
		cfg.BkApiCmdbApiGatewayUrl, cfg.BkApiUrl = gatewayURL, legacyURL
		delete(cmdbApiClients, "batch-err-tenant")
	})
	cfg.CmdbApiRateLimitQPS, cfg.CmdbApiRateLimitBurst, cfg.CmdbApiRateLimitTimeout = 100, 10, 1
	t.Setenv("BK_ADMIN_USERNAME", "")

	var callCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": true,
				"data": map[string]any{
					"count": 15,
					"info":  []any{},
				},
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	cfg.BkApiCmdbApiGatewayUrl = server.URL
	client, err := GetCmdbApi("batch-err-tenant")
	require.NoError(t, err)

	_, err = BatchApiRequest(
		5,
		func(resp any) (int, error) {
			m, _ := resp.(map[string]any)
			data, _ := m["data"].(map[string]any)
			count, _ := data["count"].(float64)
			return int(count), nil
		},
		func(page int) define.Operation {
			return client.ListServiceInstanceDetail().SetBody(map[string]any{"page": map[string]int{"start": page * 5, "limit": 5}})
		},
		3,
	)
	require.ErrorContains(t, err, "failed to send the rest requests")
}
