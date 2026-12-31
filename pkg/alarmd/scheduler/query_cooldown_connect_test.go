// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// The connection to the query service gives up by itself after 5 s and a TLS
// handshake after 10 s (cmd/alarmd newPhaseTwoUQHTTPClient), and a storage
// that hangs is given up by the query service after 30 s; a query service
// without the storage's own reason answers that as a refusal. A Query Group of
// quick queries that went through two such outages in a day is let out by the
// first answer after the second as after the first.
func TestTwoOutagesInADayHoldAQuickQueryNoLonger(t *testing.T) {
	quickRuns := []int64{41, 44, 48, 43, 50, 46, 42, 47}
	for _, test := range []struct {
		name   string
		fail   int64
		reason string
	}{
		{"a gateway away", 52, contract.ReasonQueryUnavailable},
		{"connecting", 5_001, contract.ReasonQueryUnavailable},
		{"the TLS handshake", 10_001, contract.ReasonQueryUnavailable},
		{"a storage that hangs", 30_001, contract.ReasonQueryUnavailable},
		{"a storage that hangs, answered as a refusal", 30_001, contract.ReasonQueryRejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := newCeilingPool(t, newMemoryCooldownStore(), 1)
			pool.enter(quickRuns, test.fail, test.reason)
			pool.round(timed(45, ""))
			if pool.in() {
				t.Fatalf("the first outage: still in the pool under rule %q", pool.lastRule())
			}
			pool.now = pool.now.Add(time.Hour)
			pool.enter(quickRuns, test.fail, test.reason)
			began, answers := pool.now, 0
			for pool.in() && answers < 20 {
				pool.round(timed(45, ""))
				answers++
			}
			if answers != 1 {
				t.Fatalf("the second outage: %d answers over %s before it was let out, the last under rule %q; want one", answers, pool.now.Sub(began), pool.lastRule())
			}
		})
	}
}
