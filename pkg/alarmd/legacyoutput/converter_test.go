// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package legacyoutput

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

type snapshotRecorder struct {
	batches   int
	snapshots []Snapshot
	err       error
}

func (s *snapshotRecorder) SaveBatch(_ context.Context, snapshots []Snapshot) error {
	s.batches++
	s.snapshots = append(s.snapshots, snapshots...)
	return s.err
}

func TestLocalConverterMatchesPythonAdapter(t *testing.T) {
	raw, err := os.ReadFile("../kafka/testdata/python-legacy-adapter.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		PythonTime int64 `json:"python_time"`
		Params     struct {
			Tenant     string                     `json:"bk_tenant_id"`
			Biz        int64                      `json:"bk_biz_id"`
			Strategies map[string]json.RawMessage `json:"strategies"`
			Events     []struct {
				ID         string                     `json:"event_id"`
				Key        string                     `json:"strategy_key"`
				Kind       string                     `json:"event_kind"`
				Level      uint32                     `json:"primary_level_id"`
				Item       int64                      `json:"item_id"`
				Time       int64                      `json:"source_time"`
				Times      []int64                    `json:"anomaly_timestamps"`
				Dimensions map[string]json.RawMessage `json:"dimensions"`
				Fields     []string                   `json:"dimension_fields"`
				Values     map[string]json.RawMessage `json:"values"`
				Value      json.RawMessage            `json:"value"`
			} `json:"events"`
		} `json:"params"`
		Response struct {
			Events []struct {
				Payload string `json:"payload_json"`
				MD5     string `json:"dedupe_md5"`
			} `json:"events"`
		} `json:"response"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	var events []contract.TriggerEventV1
	for _, item := range fixture.Params.Events {
		item.Values["value"] = item.Value
		var strategy struct {
			ID int64 `json:"id"`
		}
		json.Unmarshal(fixture.Params.Strategies[item.Key], &strategy)
		events = append(events, contract.TriggerEventV1{EventID: item.ID, TenantID: fixture.Params.Tenant, BusinessID: strconv.FormatInt(fixture.Params.Biz, 10), PlanRef: contract.RuntimePlanRefV1{StrategyID: strconv.FormatInt(strategy.ID, 10)}, EventKind: item.Kind, PrimaryLevelID: item.Level, RecordRef: contract.TriggerRecordRefV1{SourceTime: item.Time, Dimensions: item.Dimensions}, Observed: contract.TriggerObservedV1{Values: item.Values}, LegacyOutput: &contract.LegacyEventContext{Configuration: contract.FreezeLegacyOutput(&contract.LegacyOutputContext{Strategy: fixture.Params.Strategies[item.Key], DimensionFields: item.Fields, ItemID: strconv.FormatInt(item.Item, 10)}), AnomalyTimestamps: item.Times}})
	}
	store := &snapshotRecorder{}
	// The oracle's description is alarmd's own line as it was written in English (package i18n): the comparison is of
	// the protocol, so the converter writes in English here.
	converter := Converter{Store: store, Now: func() time.Time { return time.Unix(fixture.PythonTime, 0) },
		Language: func() i18n.Language { return i18n.English }}
	// The oracle was captured by calling Python's adapter directly, which will
	// stamp any status it is handed. Python's trigger never hands it one: it
	// builds every event from the anomaly list. So the recovery row records
	// what the adapter would do, not what the protocol carries, and the
	// converter refuses it rather than reproducing it.
	anomalies := make([]contract.TriggerEventV1, 0, len(events))
	for _, event := range events {
		if event.EventKind != contract.TriggerEventAbnormal {
			if _, err := converter.ConvertBatch(context.Background(), []contract.TriggerEventV1{event}); err == nil {
				t.Fatalf("converter accepted a %q event", event.EventKind)
			}
			continue
		}
		anomalies = append(anomalies, event)
	}
	events = anomalies
	got, err := converter.ConvertBatch(context.Background(), events)
	if err != nil {
		t.Fatal(err)
	}
	if store.batches != 1 || len(store.snapshots) != 1 {
		t.Fatal("snapshot writes were not deduplicated per batch")
	}
	for i, event := range got {
		var actual, expected map[string]any
		json.Unmarshal(event.Payload, &actual)
		json.Unmarshal([]byte(fixture.Response.Events[i].Payload), &expected)
		// UQ's canonical primary field is named value; retain it in original values.
		expected["extra_info"].(map[string]any)["origin_alarm"].(map[string]any)["data"].(map[string]any)["values"].(map[string]any)["value"] = expected["extra_info"].(map[string]any)["origin_alarm"].(map[string]any)["data"].(map[string]any)["value"]
		// The oracle was captured after Event.clean(), which computes and adds
		// dedupe_md5. The producer pushes the adapter's output as it is, so the
		// field is not on the wire - 200 events sampled from the live topic
		// carry none. Emitting it would hand the downstream fingerprint to this
		// converter, because the reader takes the payload's value when present
		// and only computes its own when it is absent.
		delete(expected, "dedupe_md5")
		// Python's access stamps each record with the time it processed it
		// (records.py:244) and the adapter carries the record's data as it is
		// (adapter.py:165); the alert builder decides an event is expired from
		// it, and falls back to the data time without it (event.py:394-415).
		// The oracle was captured from records that never went through access,
		// so it has none. This converter's processing time is the
		// conversion's, the one its trigger_time carries - not the data time.
		expected["extra_info"].(map[string]any)["origin_alarm"].(map[string]any)["data"].(map[string]any)["access_time"] = float64(fixture.PythonTime)
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("local Python protocol differs:\ngot %s\nwant %s", event.Payload, fixture.Response.Events[i].Payload)
		}
		if event.DedupeMD5 != fixture.Response.Events[i].MD5 {
			t.Fatal("Python dedupe bytes differ")
		}
	}
}

// Every snapshot goes to the one Redis the alert builder reads, and it keeps
// Python's one-hour TTL so an alarmd write is indistinguishable from Python's.
func TestServiceSnapshotWritesEveryStrategyWithPythonTTL(t *testing.T) {
	client := startSnapshotRedis(t)
	store := RedisSnapshotStore{Client: client}
	ctx := context.Background()
	if err := store.SaveBatch(ctx, []Snapshot{
		{9, "prefix.cache.strategy.snapshot.9.1", json.RawMessage(`{"id":9}`)},
		{1048577, "prefix.cache.strategy.snapshot.1048577.1", json.RawMessage(`{"id":1048577}`)},
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"prefix.cache.strategy.snapshot.9.1", "prefix.cache.strategy.snapshot.1048577.1"} {
		if client.Exists(ctx, key).Val() != 1 {
			t.Fatalf("%s was not written", key)
		}
		if client.TTL(ctx, key).Val() < 3599*time.Second {
			t.Fatalf("%s does not carry Python's one-hour TTL", key)
		}
	}
	if err := store.SaveBatch(ctx, []Snapshot{{0, "bad", json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("a snapshot without a strategy identity was accepted")
	}
	if err := (RedisSnapshotStore{}).SaveBatch(ctx, []Snapshot{{1, "k", json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("a store with no client accepted a write")
	}
}

func startSnapshotRedis(t *testing.T) *redis.Client {
	t.Helper()
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr})
	t.Cleanup(func() { client.Close() })
	return client
}
