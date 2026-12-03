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
	"fmt"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"gopkg.in/h2non/gentleman.v2"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
)

// All CMDB clients in the worker share the same budget, including across tenants.
var sharedTransport = sync.OnceValue(func() *rateLimitedTransport {
	return &rateLimitedTransport{
		limiter: rate.NewLimiter(rate.Limit(cfg.CmdbApiRateLimitQPS), cfg.CmdbApiRateLimitBurst),
		timeout: time.Duration(cfg.CmdbApiRateLimitTimeout) * time.Second,
	}
})

type rateLimitedTransport struct {
	limiter *rate.Limiter
	timeout time.Duration
}

func (t *rateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), t.timeout)
	err := t.limiter.Wait(ctx)
	cancel()
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("wait for CMDB request rate limit: %w", err)
	}
	return gentleman.DefaultTransport.RoundTrip(req)
}
