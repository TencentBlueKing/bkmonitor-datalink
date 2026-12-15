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
	"fmt"
	"reflect"
	"testing"
	"time"
)

// What the fleet names off the copy held (016 section 5.7): each table whose switchover has been open - its to not
// written - for longer than an hour, with its kind and from, and each field the read that made the copy refused, both
// by table. A switchover open for less, or closed, is not named; a read that fails keeps what the copy said, and a hash
// gone says nothing.
func TestTheReaderNamesASwitchoverOpenPastAnHourAndTheRecordsItRefused(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	now := clock.Unix()
	hash := &fakeHash{values: map[string]string{"__schema__": "1",
		"tenant|system.mem":         fmt.Sprintf(`[{"kind":"enable","from":%d,"to":null,"applied":false}]`, now-3601),
		"tenant|system.cpu_summary": fmt.Sprintf(`[{"kind":"enable","from":%d,"to":null,"applied":false}]`, now-600),
		"tenant|system.disk":        fmt.Sprintf(`[{"kind":"enable","from":%d,"to":%d,"applied":true}]`, now-7200, now-7000),
		"tenant|system.net":         `oops`,
		"system.load":               `[]`}}
	reader := readerOf(hash, &clock, &heard{})
	ctx := context.Background()
	want := Health{OpenLong: []Open{{Table: "tenant|system.mem", Kind: "enable", From: now - 3601}},
		Malformed: []string{"system.load", "tenant|system.net"}}
	// The two lists alone: when the copy was read is TestTheReaderSaysWhenItsCopyWasReadAndWhatItsLatestReadCameTo's.
	named := func(health Health) Health { return Health{OpenLong: health.OpenLong, Malformed: health.Malformed} }
	if got := named(reader.Health(ctx, clock)); !reflect.DeepEqual(got, want) {
		t.Fatalf("health %+v, want %+v", got, want)
	}
	hash.err = errors.New("fixture: the cache did not answer")
	clock = clock.Add(time.Minute)
	if got := named(reader.Health(ctx, clock)); !reflect.DeepEqual(got, want) {
		t.Fatalf("after a failed read: %+v, want the copy's %+v", got, want)
	}
	hash.err, hash.values = nil, nil
	clock = clock.Add(time.Minute)
	if got := named(reader.Health(ctx, clock)); !reflect.DeepEqual(got, Health{}) {
		t.Fatalf("the hash gone: %+v, want nothing named", got)
	}
}

// Health says how old the copy is: when the read that made it was, and what the latest read came to. A read that
// fails, or reads a hash of another schema, keeps the copy and its time and says so; a hash gone is a read too, of
// nothing, at its own time.
func TestTheReaderSaysWhenItsCopyWasReadAndWhatItsLatestReadCameTo(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	hash := &fakeHash{values: map[string]string{"__schema__": "1",
		"tenant|system.mem": `[{"kind":"enable","from":1000,"to":null,"applied":false}]`}}
	reader := readerOf(hash, &clock, &heard{})
	ctx := context.Background()
	if got := reader.Health(ctx, clock); !got.ReadAt.Equal(clock) || got.LastRead != ReadOK {
		t.Fatalf("read at %v, latest %q; want %v and ok", got.ReadAt, got.LastRead, clock)
	}
	read := clock
	for _, cell := range []struct {
		name   string
		values map[string]string
		err    error
		latest string
	}{
		{name: "failed", err: errors.New("fixture: the cache did not answer"), latest: ReadFailed},
		{name: "another schema", values: map[string]string{"__schema__": "2"}, latest: ReadSchemaUnsupported},
	} {
		hash.values, hash.err = cell.values, cell.err
		clock = clock.Add(time.Minute)
		if got := reader.Health(ctx, clock); !got.ReadAt.Equal(read) || got.LastRead != cell.latest || len(got.OpenLong) != 1 {
			t.Fatalf("%s: read at %v, latest %q, open %v; want the copy of %v kept and %s", cell.name, got.ReadAt,
				got.LastRead, got.OpenLong, read, cell.latest)
		}
	}
	hash.values, hash.err = nil, nil
	clock = clock.Add(time.Minute)
	if got := reader.Health(ctx, clock); !got.ReadAt.Equal(clock) || got.LastRead != ReadAbsent || got.OpenLong != nil {
		t.Fatalf("the hash gone: read at %v, latest %q, open %v; want %v, absent and nothing", got.ReadAt, got.LastRead,
			got.OpenLong, clock)
	}
}
