// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"encoding/json"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
)

// Sent reports a live ACK or an opening from the shared record. Only
// this runner can skip the check for a later alert. A search hit by
// itself is never a send. An ACK later than the high vetoes an old low.
func (c *Copy) Sent(holding uint64, tenant, strategy, key string, prior int64) (current, sent, later bool) {
	now := c.options.Now()
	m := member{key: StrategyKey{TenantID: tenant, StrategyID: strategy}, fingerprint: key}
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.words[m]
	if !ok || !c.stands(m, w, now) {
		return false, false, false
	}
	if w.kind == kindRecorded {
		return false, w.recoveredAt.IsZero(), false
	}
	if w.kind != kindOwnSent || w.source <= 0 {
		return false, false, false
	}
	if w.source > prior {
		return false, false, true
	}
	return holding != 0 && holding == w.holding, true, false
}

// PriorOpenings makes a bounded check of first lows following a high
// acknowledged elsewhere. Never publish this answer as a new cache
// entry: it belongs to this batch only, before its next ACK.
func (c *Copy) PriorOpenings(ctx context.Context, tenant, strategy string, keys []string) map[string]int64 {
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	select {
	case c.checks <- struct{}{}:
		defer func() { <-c.checks }()
	case <-ctx.Done():
		c.count(OutcomeReadFailed, 1)
		return nil
	}
	found := make(map[string]int64)
	for len(keys) > 0 {
		n := min(len(keys), BatchSize)
		query, err := ReadQuery(c.options.EventSourceID, keys[:n])
		if err != nil || ctx.Err() != nil || !c.admitCheck() {
			c.count(OutcomeReadFailed, 1)
			break
		}
		c.count(OutcomeRequest, 1)
		page, err := c.options.Link.Search(ctx, tenant, query, "", BatchSize)
		if err != nil {
			c.failed(err)
			// Retry one transient failure while this batch still owns the low.
			// Never bypass the pass limit or retry a refused request.
			status := linkdmanage.Status(err)
			if (status != 0 && status < 500) || linkdmanage.Unsupported(err) {
				break
			}
			select {
			case <-ctx.Done():
				return found
			case <-time.After(100 * time.Millisecond):
			}
			if ctx.Err() != nil || !c.admitCheck() {
				break
			}
			c.count(OutcomeRequest, 1)
			page, err = c.options.Link.Search(ctx, tenant, query, "", BatchSize)
			if err != nil {
				c.failed(err)
				break
			}
		}
		if page.Next != "" || len(page.Items) > n {
			c.count(OutcomeReadFailed, 1)
			break
		}
		asked := make(map[string]bool, n)
		for _, key := range keys[:n] {
			asked[key] = true
		}
		for _, item := range page.Items {
			label, ok := item.Label("strategy_id")
			if _, sent := asked[item.Fingerprint]; !sent {
				c.count(OutcomeForeignItem, 1)
				continue
			}
			var begin time.Time
			if !asked[item.Fingerprint] || item.TenantID != tenant || item.EventSourceID != c.options.EventSourceID || item.Status != "active" ||
				!ok || label != strategy || json.Unmarshal(item.BeginAt, &begin) != nil || begin.Unix() <= 0 {
				delete(found, item.Fingerprint)
				c.count(OutcomeReadFailed, 1)
			} else {
				found[item.Fingerprint] = begin.Unix()
			}
			asked[item.Fingerprint] = false
		}
		keys = keys[n:]
	}
	return found
}

// At most one additional request in flight, bounded independently of
// the regular pass so a surge of first lows cannot starve that pass.
func (c *Copy) admitCheck() bool {
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unsupported && now.Before(c.retryAt) {
		return false
	}
	if c.checkFrom.IsZero() || now.Sub(c.checkFrom) >= PassInterval {
		c.checkFrom = now
		c.checkCount = 0
	}
	if c.checkCount >= RequestsPerPass {
		return false
	}
	c.checkCount++
	return true
}
