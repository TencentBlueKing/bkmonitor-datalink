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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
)

var _ realtimeperiod.ChannelStates = (*controlplane.RealtimeChannelStates)(nil)

// channelRecord is a channel record as the strategy publisher writes it.
func channelRecord(sourceKind string, appliedAt string) string {
	return `{"topic":"inner_2_table","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"` + sourceKind +
		`","phase":"Ok","applied_items":[{"strategy_id":101,"item_id":1,"query_md5":"query-1"}],"applied_at":` + appliedAt +
		`,"refused_items":[]}`
}

// An item of a table whose channel record covers it - its strategy, its item
// and its query digest among the applied items - is judged for no data from
// the record's applied_at and 90 s. Until then it has not taken effect: its
// query changed since the rules were applied, another item, no record for
// the table, a channel whose source is not resolved, rules not yet read back
// as applied, no hash at all. A table's items are asked together, its
// record read once, the read the control plane's.
func TestAnItemIsJudgedForNoDataFromItsChannelsAppliedAtAndNinetySeconds(t *testing.T) {
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	const prefix = "bkmonitorv3.strategy"
	if err := client.HSet(ctx, prefix+".realtime_channels", "__schema__", "1",
		"tenant|2_table", channelRecord("k8s", "1700000000"),
		"tenant|3_unresolved", channelRecord("", "1700000000"),
		"tenant|4_unapplied", channelRecord("k8s", "null")).Err(); err != nil {
		t.Fatal(err)
	}
	// From here on, the only calls are the reads under test.
	callers := &redistest.CallerHook{}
	client.AddHook(callers)
	states := controlplane.NewRealtimeChannelStates(client, prefix)
	item := contract.RealtimeItemKey{StrategyID: 101, ItemID: 1, QueryMD5: "query-1"}

	changed := contract.RealtimeItemKey{StrategyID: 101, ItemID: 1, QueryMD5: "query-2"}
	another := contract.RealtimeItemKey{StrategyID: 101, ItemID: 2, QueryMD5: "query-1"}
	from, err := states.NoDataFrom(ctx, "tenant", "2_table", []contract.RealtimeItemKey{item, changed, another})
	if err != nil || len(from) != 1 || from[item] != 1700000000*1000+90*1000 {
		t.Fatalf("the table's items: from %v err %v, want only the applied one, from applied_at and 90 s", from, err)
	}
	for name, table := range map[string]string{
		"no record for the table": "9_none",
		"its source not resolved": "3_unresolved",
		"rules not yet applied":   "4_unapplied",
	} {
		if from, err := states.NoDataFrom(ctx, "tenant", table, []contract.RealtimeItemKey{item}); err != nil || len(from) != 0 {
			t.Errorf("%s: from %v err %v, want not taken effect", name, from, err)
		}
	}
	read := callers.Callers()
	if len(read) != 4 {
		t.Fatalf("%d reads recorded, want one per table asked", len(read))
	}
	for _, caller := range read {
		if caller != redisfailure.CallerControlPlane {
			t.Fatalf("a channel state read made for %q, want the control plane's", caller)
		}
	}
	if err := client.Del(ctx, prefix+".realtime_channels").Err(); err != nil {
		t.Fatal(err)
	}
	if from, err := states.NoDataFrom(ctx, "tenant", "2_table", []contract.RealtimeItemKey{item}); err != nil || len(from) != 0 {
		t.Fatalf("no hash: from %v err %v, want not taken effect", from, err)
	}
}

// A record that could not be read is an error naming why - the hash of
// another schema, a record that does not decode, the read itself failing -
// told apart from an item that has not taken effect.
func TestAChannelStateThatCouldNotBeReadIsAnErrorNamingWhy(t *testing.T) {
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	const prefix = "bkmonitorv3.strategy"
	states := controlplane.NewRealtimeChannelStates(client, prefix)
	item := contract.RealtimeItemKey{StrategyID: 101, ItemID: 1, QueryMD5: "query-1"}
	for _, cell := range []struct {
		name   string
		fields []any
		want   string
	}{
		{"another schema", []any{"__schema__", "2", "tenant|2_table", channelRecord("k8s", "1700000000")}, controlplane.RealtimeChannelsSchemaUnsupported},
		{"a record that does not decode", []any{"__schema__", "1", "tenant|2_table", "{"}, controlplane.RealtimeChannelRecordMalformed},
	} {
		if err := client.Del(ctx, prefix+".realtime_channels").Err(); err != nil {
			t.Fatal(err)
		}
		if err := client.HSet(ctx, prefix+".realtime_channels", cell.fields...).Err(); err != nil {
			t.Fatal(err)
		}
		from, err := states.NoDataFrom(ctx, "tenant", "2_table", []contract.RealtimeItemKey{item})
		if len(from) != 0 || err == nil || controlplane.RealtimeChannelStateResult(err) != cell.want {
			t.Errorf("%s: from %v err %v (%q), want an error naming %q", cell.name, from, err, controlplane.RealtimeChannelStateResult(err), cell.want)
		}
	}
	_ = client.Close()
	if from, err := states.NoDataFrom(ctx, "tenant", "2_table", []contract.RealtimeItemKey{item}); len(from) != 0 || controlplane.RealtimeChannelStateResult(err) != controlplane.RealtimeChannelsFailed {
		t.Fatalf("a failed read: from %v err %v, want an error naming %q", from, err, controlplane.RealtimeChannelsFailed)
	}
	if controlplane.RealtimeChannelStateResult(nil) != "" {
		t.Fatal("no error names an outcome")
	}
}
