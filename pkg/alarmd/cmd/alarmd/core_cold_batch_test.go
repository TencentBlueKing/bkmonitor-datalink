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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
)

func TestColdBatch(t *testing.T) { runColdBatch(t, false) }

func TestColdTransient(t *testing.T) { runColdBatch(t, true) }

func runColdBatch(t *testing.T, transient bool) {
	var doc map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &doc); err != nil {
		t.Fatal(err)
	}
	triggering(1, 1)(doc)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	modes := []string{"missing", "closed", "late", "no_low", "record", "bad_time", "missing_time", "racing", "record_empty", "unknown_empty", "newer_ack"}
	var hosts []string
	for i := range modes {
		hosts = append(hosts, fmt.Sprintf("192.0.2.%d", i+11))
	}
	var link *restartLink
	var reads atomic.Int32
	var installed atomic.Bool
	var begin = map[string]any{}
	f := openRealtimeSwitchFullOver(t, false, raw, realtimeSwitchSeries{hosts: hosts, configure: func(f *realtimeSwitchFull, c *config.Config) {
		link = startRestartLink(t, f.redis)
		stub := lifecycleLink(f.redis)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !installed.Load() || r.URL.Path != "/api/v1/alerts/search" {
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
			if n := reads.Add(1); transient && n == 1 {
				t.Logf("first search failed: %s", req.Query)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			items := lifecycleLinkSearch(r.Context(), f.redis, req.Tenant, req.Query)
			for _, item := range items {
				if v, ok := begin[item["fingerprint"].(string)]; ok {
					item["begin_at"] = v
				}
			}
			t.Logf("search %d %s -> %d", reads.Load(), req.Query, len(items))
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next": ""})
		}))
		t.Cleanup(server.Close)
		link.url = server.URL
		link.configure(c)
	}})
	f.warmPolled(f.onlyGroup())
	group, p := f.toRealtime()
	f.realtimeSlot(group, p, 95)
	f.alertsPerHost(p, hosts)
	opening := f.eventsAt(p)
	link.take(opening)
	ctx := context.Background()
	store, err := openepisodes.NewStore(f.redis, f.cfg.Redis.StatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	key := openepisodes.Key{TenantID: opening[0].TenantID, StrategyID: opening[0].PlanRef.StrategyID}
	wr := f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort).record
	show := func(label string) {
		r, err := store.Load(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: queued=%d stored=%d", label, wr.Pending(), len(r.Entries))
	}
	show("after ACK and commit")
	f.stop()
	show("orderly release")
	ids := map[string]string{}
	for i, m := range modes {
		_, events := eventsAbout(opening, "host", hosts[i])
		fp := events[0].DedupeMD5
		ids[m] = fp
		if m != "record" && m != "record_empty" {
			if err := store.Forget(ctx, key, []string{fp}); err != nil {
				t.Fatal(err)
			}
		}
		begin[fp] = time.Unix(p-60, 0).UTC()
		switch m {
		case "closed", "record_empty", "unknown_empty", "newer_ack":
			if n, err := f.redis.SRem(ctx, lifecycleLinkPrefix+":"+key.TenantID+":"+key.StrategyID, fp).Result(); err != nil || n != 1 {
				t.Fatalf("close %v %v", n, err)
			}
		case "late":
			begin[fp] = time.Unix(p+60, 0).UTC()
		case "bad_time":
			begin[fp] = "damaged"
		case "missing_time":
			delete(begin, fp)
		}
	}
	show("injected missing")
	installed.Store(true)
	low := slices.Delete(slices.Clone(hosts), 3, 4)
	f.reportOnly(low...)
	f.takeOver(group)
	f.clock.Store(p + 61)
	f.awaitHeld()
	// Seed an old local ACK, as on a fast return to the previous
	// process. Redis no longer lists it. This is explicit injection.
	port := f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort)
	for i, m := range modes {
		if m != "late" && m != "closed" && m != "newer_ack" {
			continue
		}
		_, old := eventsAbout(opening, "host", hosts[i])
		if m == "newer_ack" {
			old[0].RecordRef.SourceTime = p + 60
		}
		port.copy.Acknowledged(old)
		open, known := port.copy.Known(key.TenantID, key.StrategyID, ids[m])
		if !open || !known {
			t.Fatal("old ACK not installed")
		}
		t.Logf("%s cached prior ACK %v", m, open)
	}
	for i, m := range modes {
		if m != "no_low" {
			f.reportOnly(hosts[i])
			f.reader.Load().point(10, (p+35)*1000)
		}
	}
	f.reportOnly(hosts[len(modes)-1])
	f.reader.Load().point(95, (p+61)*1000)
	f.reportOnly(low...)
	f.closeOut(p + 60)
	f.runRealtime(group, p+60)
	t.Logf("after low reads=%d", reads.Load())
	f.readOpenAlerts()
	f.reportOnly(hosts...)
	f.reader.Load().point(95, (p+98)*1000)
	f.reportOnly(hosts...)
	f.closeOut(p + 120)
	f.runRealtime(group, p+120)
	seen := map[string]bool{}
	for _, m := range modes {
		var got []string
		for _, e := range f.sink.snapshot() {
			if e.DedupeMD5 != ids[m] || e.RecordRef.SourceTime < p {
				continue
			}
			t.Logf("%s %s %s@%d id=%s replay=%t", m, ids[m], e.EventKind, e.RecordRef.SourceTime-p, e.EventID, seen[e.EventID])
			if !seen[e.EventID] {
				got = append(got, fmt.Sprintf("%s@%d", e.EventKind, e.RecordRef.SourceTime-p))
				seen[e.EventID] = true
			}
		}
		want := []string{"ABNORMAL@60"}
		if m == "missing" || m == "racing" || m == "record" || m == "record_empty" || m == "closed" {
			want = []string{"RECOVERY@0", "ABNORMAL@60"}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s got %v want %v", m, got, want)
		}
	}
}
