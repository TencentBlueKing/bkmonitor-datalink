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
	"reflect"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// Each round reads the channel records with the strategies and leaves the
// admission closed. A read that fails, or a hash of a schema this build does
// not read, keeps what the last good read returned; a hash that is gone is
// no records.
func TestARoundsRealtimeInputKeepsItsLastGoodRecords(t *testing.T) {
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	const prefix = "bkmonitorv3.strategy"
	record := `{"topic":"inner_system_cpu","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"plugin_flat",` +
		`"phase":"Ok","applied_items":[{"strategy_id":101,"item_id":1,"query_md5":"q"}],"applied_at":1700000000,"refused_items":[]}`
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
		t.Fatal(err)
	}
	round := newRealtimeInputRound(client, prefix, nil, nil)
	key := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	// Before its first good read there is none to keep: the round says they are not read, a hash that is not this
	// build's to read or a read that fails alike.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if input := round.read(cancelled); !input.ChannelsUnread || len(input.Channels) != 0 {
		t.Fatalf("no read taken yet: %+v, want the records not read", input)
	}
	input := round.read(ctx)
	if input.ChannelsUnread {
		t.Fatal("a good read: the records are said not to be read")
	}
	if input.Admission.Admitted || len(input.Channels) != 1 || input.Channels[key].Topic != "inner_system_cpu" {
		t.Fatalf("input %+v, want the record and the admission closed", input)
	}
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "2").Err(); err != nil {
		t.Fatal(err)
	}
	if input := round.read(ctx); len(input.Channels) != 1 {
		t.Fatalf("a hash of another schema: %d records, want the last good one kept", len(input.Channels))
	}
	if err := client.Del(ctx, prefix+".realtime_channels").Err(); err != nil {
		t.Fatal(err)
	}
	if input := round.read(ctx); len(input.Channels) != 0 || input.ChannelsUnread {
		t.Fatalf("a hash that is gone: %d records, not read %t, want none, read", len(input.Channels), input.ChannelsUnread)
	}
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
		t.Fatal(err)
	}
	if input := round.read(ctx); len(input.Channels) != 1 {
		t.Fatal("the record written again was not read")
	}
	_ = client.Close()
	if input := round.read(ctx); len(input.Channels) != 1 {
		t.Fatalf("a read that failed: %d records, want the last good one kept", len(input.Channels))
	}
}

// Each round's read of the channel records is heard by its outcome, and each record an ok read refused by its own
// (016 B8 section 2): a hash of one good record and one whose field names no result table is ok and record_malformed;
// a hash of another schema, one that is gone and a read that fails are each their one outcome.
func TestARoundsReadOfTheChannelRecordsIsHeardByOutcome(t *testing.T) {
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	const prefix = "bkmonitorv3.strategy"
	record := `{"topic":"inner_system_cpu","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"plugin_flat",` +
		`"phase":"Ok","applied_items":[{"strategy_id":101,"item_id":1,"query_md5":"q"}],"applied_at":1700000000,"refused_items":[]}`
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "1", "tenant-a|system.cpu", record,
		"no-result-table", record).Err(); err != nil {
		t.Fatal(err)
	}
	var heard []string
	round := newRealtimeInputRound(client, prefix, nil, func(result string) { heard = append(heard, result) })
	read := func(want ...string) {
		t.Helper()
		heard = nil
		round.read(ctx)
		if !reflect.DeepEqual(heard, want) {
			t.Fatalf("heard %v, want %v", heard, want)
		}
	}
	read(controlplane.RealtimeChannelsOK, controlplane.RealtimeChannelRecordMalformed)
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "2").Err(); err != nil {
		t.Fatal(err)
	}
	read(controlplane.RealtimeChannelsSchemaUnsupported)
	if err := client.Del(ctx, prefix+".realtime_channels").Err(); err != nil {
		t.Fatal(err)
	}
	read(controlplane.RealtimeChannelsAbsent)
	_ = client.Close()
	read(controlplane.RealtimeChannelsFailed)
}
