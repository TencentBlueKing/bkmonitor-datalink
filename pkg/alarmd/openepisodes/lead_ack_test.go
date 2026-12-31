// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package openepisodes_test

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
)

func TestLeadCrossOwnerRelease(t *testing.T) {
	for _, mode := range []string{"flush", "release"} {
		t.Run(mode, func(t *testing.T) {
			server := redistest.Start(t)
			if server == nil {
				t.Fatal("isolated redis required")
			}
			client := server.Client()
			ctx := context.Background()
			clk := &clock{at: time.Unix(1800000000, 0)}
			a, b := newWorker(t, client, clk), newWorker(t, client, clk)
			ack := func(w worker, h uint64, kind string, slot int64) {
				ev := envelope(kind, 1)
				ev.RecordRef.SourceTime = 1800000000 + slot*60
				ev.LevelResults = []contract.LevelResultV1{{LevelID: 1, Priority: 1, Result: contract.LevelResultAbnormal}}
				if kind == contract.TriggerEventRecovery {
					ev.LevelResults[0].Result = contract.LevelResultRecovery
				}
				events := []contract.TriggerEventV1{ev}
				changed := w.copy.AcknowledgedBy(h, events)
				if len(changed) != 1 {
					t.Fatal("missing ACK change")
				}
				w.writer.AcknowledgedBy(h, events, changed)
				w.writer.Flush(ctx)
			}
			// 1. One fingerprint reported by different pieces. B's low closes the episode.
			ack(a, 1, contract.TriggerEventAbnormal, 0)
			clk.at = clk.at.Add(45 * time.Second)
			ack(b, 2, contract.TriggerEventAbnormal, 1)
			if len(load(t, client).Entries) != 1 {
				t.Fatal("opening")
			}
			clk.at = clk.at.Add(60 * time.Second)
			ack(b, 2, contract.TriggerEventRecovery, 2)
			if len(load(t, client).Entries) != 0 {
				t.Fatal("closing")
			}
			// 2. Only vary planned release, then read as a new owner.
			clk.at = clk.at.Add(time.Second)
			if mode == "release" {
				a.writer.ReensureBeforeRelease(1)
			}
			a.writer.Flush(ctx)
			store, err := openepisodes.NewStore(client, prefix)
			if err != nil {
				t.Fatal(err)
			}
			gate, err := openepisodes.NewGate(openepisodes.GateOptions{Store: store, Link: noSearch{}, EventSourceID: "built_in_bk", Now: clk.now})
			if err != nil {
				t.Fatal(err)
			}
			c := newWorker(t, client, clk)
			sk := activecopy.StrategyKey{TenantID: key.TenantID, StrategyID: key.StrategyID}
			c.copy.Track(time.Minute, sk)
			entries := gate.Opened(ctx, gate.Track("A", time.Minute, key))[key]
			c.copy.Recorded(sk, entries)
			_, sent, later := c.copy.Sent(0, key.TenantID, key.StrategyID, fp(1), 1800000000)
			active := c.copy.PriorOpenings(ctx, key.TenantID, key.StrategyID, []string{fp(1)})
			t.Logf("afterClose=0 afterRelease=%d loaded=%d sent=%t later=%t active=%d", len(load(t, client).Entries), len(entries), sent, later, len(active))
			if len(entries) != 0 || sent {
				t.Error("released writer restored an episode closed by another writer")
			}
		})
	}
}
