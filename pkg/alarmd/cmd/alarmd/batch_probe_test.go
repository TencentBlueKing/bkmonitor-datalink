// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// Same fingerprint, different last highs. A manual close between the two
// triggers lets the second one create a fresh alert. Without the close,
// updating an existing alert keeps its original begin_at.
func TestBatchPriorAlias(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		oldLow, newLow, closeFirst bool
	}{
		{"older_only", true, false, true},
		{"newer_only", false, true, true},
		{"both_same_opening", true, true, false},
		{"both_reopened", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(realtimeStrategyDocument(t), &doc); err != nil {
				t.Fatal(err)
			}
			triggering(1, 1)(doc)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			var link *restartLink
			var begin atomic.Int64
			var reads atomic.Int32
			f := openRealtimeSwitchFullOver(t, false, raw, realtimeSwitchSeries{hosts: []string{realtimeHostA, realtimeHostB}, configure: func(f *realtimeSwitchFull, c *config.Config) {
				stub := lifecycleLink(f.redis)
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/v1/alerts/search" || begin.Load() == 0 {
						stub.ServeHTTP(w, r)
						return
					}
					var req struct {
						Tenant string          `json:"bk_tenant_id"`
						Query  json.RawMessage `json:"query"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return
					}
					items := lifecycleLinkSearch(r.Context(), f.redis, req.Tenant, req.Query)
					for _, item := range items {
						item["begin_at"] = time.Unix(begin.Load(), 0).UTC()
					}
					t.Logf("search=%d query=%s active=%d begin_at=%d", reads.Add(1), req.Query, len(items), begin.Load())
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next": ""})
				}))
				t.Cleanup(s.Close)
				link = &restartLink{url: s.URL, client: f.redis}
				link.configure(c)
			}})
			f.warmPolled(f.onlyGroup())
			group, end := f.toRealtime()
			p := end - 60
			// Only an unrelated host advances the watermark. Neither alias
			// receives an implicit low while the other reports a high.
			closeSlot := func(end int64) {
				f.reportOnly(realtimeHostB)
				f.closeOut(end)
				f.runRealtime(group, end)
			}
			high := func(at int64) contract.TriggerEventV1 {
				events := f.eventsAt(at + 60)
				if len(events) == 0 {
					t.Fatal("missing high")
				}
				e := events[0]
				for _, v := range events {
					if v.EventID != e.EventID || v.EventKind != contract.TriggerEventAbnormal || v.RecordRef.SourceTime != at {
						t.Fatalf("unexpected event %s at %d", v.EventKind, v.RecordRef.SourceTime)
					}
				}
				t.Logf("high=%d fp=%s series=%s dims=%s id=%s writes=%d", at, e.DedupeMD5, e.RecordRef.DimensionIdentityDigest, e.RecordRef.Dimensions, e.EventID, len(events))
				link.take(events)
				return e
			}
			f.hold(end)
			f.reportOnly(realtimeHostA)
			f.reader.Load().point(95, (p+35)*1000)
			closeSlot(end)
			a := high(p)
			if tc.closeFirst {
				n, err := f.redis.SRem(context.Background(), lifecycleLinkPrefix+":"+a.TenantID+":"+a.PlanRef.StrategyID, a.DedupeMD5).Result()
				if n != 1 || err != nil {
					t.Fatalf("manual close %d %v", n, err)
				}
			}
			coreAlias(f.reader.Load(), p+95, 95)
			closeSlot(end + 60)
			b := high(p + 60)
			if a.DedupeMD5 == "" || a.DedupeMD5 != b.DedupeMD5 || a.RecordRef.DimensionIdentityDigest == b.RecordRef.DimensionIdentityDigest || a.EventID == b.EventID {
				t.Fatal("missing alias pair")
			}
			f.stop()
			begin.Store(a.RecordRef.SourceTime)
			if tc.closeFirst {
				begin.Store(b.RecordRef.SourceTime)
			}
			f.takeOver(group)
			f.clock.Store(end + 121)
			f.awaitHeld()
			if tc.oldLow {
				f.reportOnly(realtimeHostA)
				f.reader.Load().point(10, (p+155)*1000)
			}
			if tc.newLow {
				coreAlias(f.reader.Load(), p+155, 10)
			}
			// The VM stub reports B only. With two low series its seed read
			// is short. Allow the second read at period start + 150s.
			lowEnd := end + 120
			f.reportOnly(realtimeHostB)
			f.closeOut(lowEnd)
			f.clock.Store(lowEnd + 91)
			f.await("takeover period committed", func() bool {
				f.slot()
				return f.completed(group, lowEnd)
			})
			last := f.completion(group)
			t.Logf("takeover slot=%d kind=%s reason=%s", last.Slot, last.Kind, last.ReasonCode)
			if int64(last.Slot) != lowEnd || string(last.Kind) != "FULL_COMPLETED" {
				t.Fatal("incomplete low period")
			}
			var old, newer bool
			for _, v := range f.recoveriesOf(a.DedupeMD5) {
				t.Logf("recovery=%d dims=%s id=%s", v.RecordRef.SourceTime, v.RecordRef.Dimensions, v.EventID)
				if v.RecordRef.SourceTime != p+120 {
					t.Fatal("unexpected recovery time")
				}
				old = old || v.RecordRef.DimensionIdentityDigest == a.RecordRef.DimensionIdentityDigest
				newer = newer || v.RecordRef.DimensionIdentityDigest == b.RecordRef.DimensionIdentityDigest
			}
			t.Logf("T=%d begin=T+%d reads=%d lows=(%t,%t) recovered=(%t,%t)", p, begin.Load()-p, reads.Load(), tc.oldLow, tc.newLow, old, newer)
			if reads.Load() == 0 {
				t.Error("no opening check")
			}
			if tc.closeFirst && (old || newer != tc.newLow) {
				t.Errorf("only the newer series can recover this opening, want newer=%t", tc.newLow)
			}
			if !tc.closeFirst && !old && !newer {
				t.Error("original alert was not recovered")
			}
		})
	}
}
