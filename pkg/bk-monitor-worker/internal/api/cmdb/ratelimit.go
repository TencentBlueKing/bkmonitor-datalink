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
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"gopkg.in/h2non/gentleman.v2"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	cmdbRateLimitErrorCode  = "1642903"
	defaultRateLimitQPS     = 100
	defaultRateLimitBurst   = 1
	defaultRateLimitTimeout = 10 * time.Second
	defaultMax1642903Retry  = 4
	defaultRetryBaseDelay   = time.Second
	defaultRetryMaxDelay    = 8 * time.Second
	defaultMaxCooldown      = 30 * time.Second
)

// All CMDB clients in the worker share the same budget and 1642903 cooldown, including across tenants.
var sharedTransport = sync.OnceValue(func() *rateLimitedTransport {
	return newRateLimitedTransport(
		cfg.CmdbApiRateLimitQPS,
		cfg.CmdbApiRateLimitBurst,
		time.Duration(cfg.CmdbApiRateLimitTimeout)*time.Second,
		gentleman.DefaultTransport,
	)
})

type rateLimitedTransport struct {
	limiter       *rate.Limiter
	timeout       time.Duration
	baseTransport http.RoundTripper
	maxRetries    int
	baseDelay     time.Duration
	maxDelay      time.Duration
	maxCooldown   time.Duration
	nowFn         func() time.Time
	jitterFn      func(time.Duration) time.Duration

	mu            sync.Mutex
	cooldownUntil time.Time
}

func newRateLimitedTransport(qps float64, burst int, timeout time.Duration, base http.RoundTripper) *rateLimitedTransport {
	if qps < 1 {
		qps = defaultRateLimitQPS
	}
	if burst < 1 {
		burst = defaultRateLimitBurst
	}
	if timeout <= 0 {
		timeout = defaultRateLimitTimeout
	}
	if base == nil {
		base = gentleman.DefaultTransport
	}
	return &rateLimitedTransport{
		limiter:       rate.NewLimiter(rate.Limit(qps), burst),
		timeout:       timeout,
		baseTransport: base,
		maxRetries:    defaultMax1642903Retry,
		baseDelay:     defaultRetryBaseDelay,
		maxDelay:      defaultRetryMaxDelay,
		maxCooldown:   defaultMaxCooldown,
		nowFn:         time.Now,
		jitterFn: func(d time.Duration) time.Duration {
			if d <= 0 {
				return 0
			}
			quarter := d / 4
			if quarter <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(int64(quarter)))
		},
	}
}

func (t *rateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	getBody, err := prepareReplayableBody(req)
	if err != nil {
		return nil, fmt.Errorf("buffer CMDB request body: %w", err)
	}
	// Ensure caller's original Body is closed if we exit before passing it to baseTransport or after cloning.
	defer closeRequestBody(req)

	for attempt := 0; attempt <= t.maxRetries; attempt++ {
		if err := t.waitCooldown(req.Context()); err != nil {
			return nil, fmt.Errorf("wait for CMDB rate limit cooldown: %w", err)
		}
		if err := t.waitToken(req.Context()); err != nil {
			return nil, fmt.Errorf("wait for CMDB request rate limit: %w", err)
		}

		attemptReq, err := cloneAttemptRequest(req, getBody)
		if err != nil {
			return nil, fmt.Errorf("clone CMDB request for retry: %w", err)
		}

		resp, err := t.baseTransport.RoundTrip(attemptReq)
		if err != nil || !isRateLimitResponse(resp) {
			return resp, err
		}
		if attempt == t.maxRetries {
			return resp, nil
		}

		delay := t.retryDelay(attempt, resp)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		t.extendCooldown(delay)
		logger.WarnfRate(
			2*time.Second,
			"cmdb_rate_limit_1642903",
			"CMDB request hit rate limit (status=%d, error_code=%s, path=%s), backing off %s (attempt %d/%d)",
			resp.StatusCode,
			resp.Header.Get("X-Bkapi-Error-Code"),
			req.URL.Path,
			delay,
			attempt+1,
			t.maxRetries,
		)

		if err := sleepWithContext(req.Context(), delay); err != nil {
			return nil, fmt.Errorf("wait for CMDB 1642903 retry backoff: %w", err)
		}
	}

	return nil, fmt.Errorf("unexpected exit from CMDB retry loop")
}

func (t *rateLimitedTransport) waitToken(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, t.timeout)
	defer cancel()
	return t.limiter.Wait(ctx)
}

func (t *rateLimitedTransport) waitCooldown(ctx context.Context) error {
	for {
		t.mu.Lock()
		until := t.cooldownUntil
		t.mu.Unlock()

		wait := until.Sub(t.now())
		if wait <= 0 {
			return nil
		}
		if err := sleepWithContext(ctx, wait); err != nil {
			return err
		}
	}
}

func (t *rateLimitedTransport) extendCooldown(delay time.Duration) {
	if delay <= 0 {
		return
	}
	until := t.now().Add(delay)
	t.mu.Lock()
	if until.After(t.cooldownUntil) {
		t.cooldownUntil = until
	}
	t.mu.Unlock()
}

func (t *rateLimitedTransport) retryDelay(attempt int, resp *http.Response) time.Duration {
	delay := t.baseDelay << attempt
	if t.maxDelay > 0 && delay > t.maxDelay {
		delay = t.maxDelay
	}
	if retryAfter := parseRetryAfter(resp.Header.Get("Retry-After")); retryAfter > delay {
		delay = retryAfter
	}
	if t.jitterFn != nil {
		delay += t.jitterFn(delay)
	}
	if t.maxCooldown > 0 && delay > t.maxCooldown {
		delay = t.maxCooldown
	}
	return delay
}

func (t *rateLimitedTransport) now() time.Time {
	if t.nowFn != nil {
		return t.nowFn()
	}
	return time.Now()
}

func prepareReplayableBody(req *http.Request) (func() (io.ReadCloser, error), error) {
	if req.Body == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		return req.GetBody, nil
	}
	bodyBytes, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	req.Body = nil
	if err != nil {
		return nil, err
	}
	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}, nil
}

func cloneAttemptRequest(req *http.Request, getBody func() (io.ReadCloser, error)) (*http.Request, error) {
	attemptReq := req.Clone(req.Context())
	if getBody != nil {
		body, err := getBody()
		if err != nil {
			return nil, err
		}
		attemptReq.Body = body
	}
	return attemptReq, nil
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

func isRateLimitResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if strings.TrimSpace(resp.Header.Get("X-Bkapi-Error-Code")) == cmdbRateLimitErrorCode {
		return true
	}
	return resp.StatusCode == http.StatusTooManyRequests
}

func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	seconds, err := strconv.Atoi(header)
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
