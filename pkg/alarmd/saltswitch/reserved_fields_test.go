// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package saltswitch

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// A field of the hash beginning with __ is one the publisher reserves - __acks__ and __data_labels__ beside the tables'
// records, say - and alarmd reads __schema__ and __acks__ of them: none is read as a table's record nor refused
// as one, and the tables' records read as before. A table's field that is broken - no tenant, and not reserved - is
// still refused by name; and a hash of another schema still keeps the copy held, whatever reserved fields it has.
func TestTheHashsReservedFieldsAreNoTablesRecords(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	h := &heard{}
	record := `[{"kind":"enable","from":100,"to":200,"applied":true}]`
	hash := &fakeHash{values: map[string]string{
		"__schema__": "1", "__acks__": "1", "__data_labels__": `["mylabel"]`, "__later__": "anything",
		"tenant|system.cpu": record, "system.mem": record,
	}}
	reader := readerOf(hash, &clock, h)
	windows := reader.Windows(context.Background())
	if len(windows) != 1 || len(windows["tenant|system.cpu"]) != 1 {
		t.Fatalf("windows %v, want the one table's", windows)
	}
	if !reflect.DeepEqual(h.results, []string{RecordMalformed, ReadOK}) || !reflect.DeepEqual(h.tables, []string{"system.mem"}) {
		t.Fatalf("heard %v of %v, want system.mem alone refused and the read ok", h.results, h.tables)
	}

	// Another schema, reserved fields beside it: the copy held is kept, the read said schema_unsupported.
	hash.values = map[string]string{"__schema__": "2", "__acks__": "1", "tenant|system.disk": record}
	clock = clock.Add(time.Minute)
	h.results, h.tables = nil, nil
	windows = reader.Windows(context.Background())
	if len(windows) != 1 || len(windows["tenant|system.cpu"]) != 1 || !reflect.DeepEqual(h.results, []string{ReadSchemaUnsupported}) {
		t.Fatalf("windows %v, heard %v; want the copy held kept and schema_unsupported", windows, h.results)
	}
}

// The hash says metadata waits for the Leader's confirmation before it turns salt off or changes its key where its
// __acks__ is "1" (006 design 7.2 item 3): any other value, or none, says it does not; an absent hash says it does not;
// a hash that fails to read keeps what the last one said.
func TestTheHashSaysWhetherMetadataWaitsForTheLeadersConfirmation(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	hash := &fakeHash{values: map[string]string{"__schema__": "1", "__acks__": "1"}}
	reader := readerOf(hash, &clock, &heard{})
	ctx := context.Background()
	if !reader.Acks(ctx) {
		t.Fatal(`__acks__ "1": not waited for, want waited for`)
	}
	hash.values, hash.err = nil, errors.New("connection refused")
	clock = clock.Add(time.Minute)
	if !reader.Acks(ctx) {
		t.Fatal("a read that failed: not waited for, want what the last read said kept")
	}
	hash.values, hash.err = map[string]string{"__schema__": "1", "__acks__": "0"}, nil
	clock = clock.Add(time.Minute)
	if reader.Acks(ctx) {
		t.Fatal(`__acks__ "0": waited for, want not`)
	}
	hash.values = map[string]string{"__schema__": "1", "__acks__": "1"}
	clock = clock.Add(time.Minute)
	reader.Acks(ctx)
	hash.values = nil
	clock = clock.Add(time.Minute)
	if reader.Acks(ctx) {
		t.Fatal("an absent hash: waited for, want not")
	}
}
