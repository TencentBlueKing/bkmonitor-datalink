// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmdb

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestRateLimitedTransport(qps float64, burst int, timeout time.Duration, baseDelay time.Duration) *rateLimitedTransport {
	tr := newRateLimitedTransport(qps, burst, timeout, http.DefaultTransport)
	tr.baseDelay = baseDelay
	tr.maxDelay = baseDelay * 4
	tr.maxCooldown = baseDelay * 8
	tr.jitterFn = func(time.Duration) time.Duration { return 0 }
	return tr
}

func TestRateLimitedTransportRetries1642903AndReplaysBody(t *testing.T) {
	var attempts atomic.Int32
	var seenBodies []string
	var mu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		mu.Lock()
		seenBodies = append(seenBodies, string(raw))
		mu.Unlock()

		if attempts.Add(1) <= 2 {
			w.Header().Set("X-Bkapi-Request-Id", "req-rate-limit")
			w.Header().Set("X-Bkapi-Error-Code", "1642903")
			w.Header().Set("X-Bkapi-Error-Message", "API rate limit exceeded by resource strategy")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"result":false}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": true, "data": map[string]any{"count": 1}})
	}))
	defer server.Close()

	tr := newTestRateLimitedTransport(100, 5, time.Second, 15*time.Millisecond)
	client := &http.Client{Transport: tr}

	const payload = `{"bk_biz_id":20001,"page":{"start":0,"limit":500}}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/v3/findmany/proc/service_instance/details", io.NopCloser(strings.NewReader(payload)))
	require.NoError(t, err)
	// Force GetBody=nil to verify RoundTrip buffers and replays non-GetBody streams.
	req.GetBody = nil

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(3), attempts.Load())
	require.Equal(t, []string{payload, payload, payload}, seenBodies)
}

func TestRateLimitedTransportExhausts1642903Retries(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("X-Bkapi-Request-Id", "req-exhausted")
		w.Header().Set("X-Bkapi-Error-Code", "1642903")
		w.Header().Set("X-Bkapi-Error-Message", "API rate limit exceeded by resource strategy")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":1642903}`))
	}))
	defer server.Close()

	tr := newTestRateLimitedTransport(100, 5, time.Second, 5*time.Millisecond)
	tr.maxRetries = 2
	client := &http.Client{Transport: tr}

	req, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(`{}`))
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "1642903", resp.Header.Get("X-Bkapi-Error-Code"))
	require.Equal(t, int32(3), attempts.Load())
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, `{"code":1642903}`, string(body))
}

func TestRateLimitedTransportShares1642903CooldownAcrossCallers(t *testing.T) {
	var firstHit atomic.Bool
	var secondSentAt atomic.Int64
	var cooldownStart atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first" && !firstHit.Swap(true) {
			cooldownStart.Store(time.Now().UnixNano())
			w.Header().Set("X-Bkapi-Error-Code", "1642903")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == "/second" {
			secondSentAt.Store(time.Now().UnixNano())
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	const cooldown = 80 * time.Millisecond
	tr := newTestRateLimitedTransport(100, 5, time.Second, cooldown)
	client := &http.Client{Transport: tr}

	firstReq, err := http.NewRequest(http.MethodGet, server.URL+"/first", nil)
	require.NoError(t, err)
	firstResp, err := client.Do(firstReq)
	require.NoError(t, err)
	firstResp.Body.Close()
	require.Equal(t, http.StatusOK, firstResp.StatusCode)

	// Trigger another 1642903 and launch a concurrent caller while cooldown is active.
	firstHit.Store(false)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/first", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	}()
	// Wait until /first has triggered the cooldown, then fire /second.
	require.Eventually(t, func() bool { return firstHit.Load() }, time.Second, time.Millisecond)
	go func() {
		defer wg.Done()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/second", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	}()
	wg.Wait()

	elapsed := time.Duration(secondSentAt.Load() - cooldownStart.Load())
	require.GreaterOrEqual(t, elapsed, cooldown-15*time.Millisecond)
}

func TestRateLimitedTransportRespectsContextCancelDuringBackoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Bkapi-Error-Code", "1642903")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	tr := newTestRateLimitedTransport(100, 5, time.Second, 500*time.Millisecond)
	client := &http.Client{Transport: tr}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	_, err = client.Do(req)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
