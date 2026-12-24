// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
)

// phasedRecord is a channel record as the strategy publisher writes it, in phase.
func phasedRecord(phase string) string {
	return `{"topic":"inner_2_table","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"k8s","phase":"` + phase +
		`","applied_items":[{"strategy_id":101,"item_id":1,"query_md5":"query-1"}],"applied_at":1700000000,"refused_items":[]}`
}

// A table's channel is in phase Ok or it is not, as its record says; a table
// with no record, or no hash at all, is not known either way. One read each,
// the control plane's.
func TestATablesChannelPhaseIsReadFromItsRecord(t *testing.T) {
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	const prefix = "bkmonitorv3.strategy"
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "1",
		"tenant|2_ok", phasedRecord(controlplane.RealtimeChannelPhaseOK), "tenant|3_failed", phasedRecord("Failed")).Err(); err != nil {
		t.Fatal(err)
	}
	callers := &redistest.CallerHook{}
	client.AddHook(callers)
	states := controlplane.NewRealtimeChannelStates(client, prefix)
	for _, cell := range []struct {
		table     string
		ok, known bool
	}{{"2_ok", true, true}, {"3_failed", false, true}, {"9_none", false, false}} {
		if ok, known, err := states.PhaseOK(ctx, "tenant", cell.table); err != nil || ok != cell.ok || known != cell.known {
			t.Errorf("%s: ok %v known %v err %v, want ok %v known %v", cell.table, ok, known, err, cell.ok, cell.known)
		}
	}
	read := callers.Callers()
	if len(read) != 3 {
		t.Fatalf("%d reads recorded, want one per call", len(read))
	}
	for _, caller := range read {
		if caller != redisfailure.CallerControlPlane {
			t.Fatalf("a phase read made for %q, want the control plane's", caller)
		}
	}
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "2").Err(); err != nil {
		t.Fatal(err)
	}
	if _, known, err := states.PhaseOK(ctx, "tenant", "2_ok"); known || controlplane.RealtimeChannelStateResult(err) != controlplane.RealtimeChannelsSchemaUnsupported {
		t.Fatalf("another schema: known %v err %v, want an error naming %q", known, err, controlplane.RealtimeChannelsSchemaUnsupported)
	}
	if err := client.Del(ctx, prefix+".realtime_channels").Err(); err != nil {
		t.Fatal(err)
	}
	if ok, known, err := states.PhaseOK(ctx, "tenant", "2_ok"); ok || known || err != nil {
		t.Fatalf("no hash: ok %v known %v err %v, want not known", ok, known, err)
	}
	_ = client.Close()
	if _, known, err := states.PhaseOK(ctx, "tenant", "2_ok"); known || controlplane.RealtimeChannelStateResult(err) != controlplane.RealtimeChannelsFailed {
		t.Fatalf("a failed read: known %v err %v, want an error naming %q", known, err, controlplane.RealtimeChannelsFailed)
	}
}
