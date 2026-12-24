// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// A memory a round empties is still a record: the write that removes its last group leaves its header, and the key
// with it (016 B9 6.1, item 3). A piece's sources are read up a level only where one holds no record, so an emptied
// one read as none would bring back the absences of the level above.
func TestAMemoryEmptiedIsStillARecordOnARealServer(t *testing.T) {
	server := startNoDataServer(t)
	ctx := context.Background()
	const key = "record"
	if outcome, err := server.backend.ApplyHashDelta(ctx, HashDeltaWrite{
		Key: key, HeaderField: noDataHeaderField, ExpectedMissing: true, Header: []byte("header-1"),
		Set: []HashField{{Name: "g:a", Value: []byte("p")}, {Name: "g:b", Value: []byte("p")}}, TTL: time.Minute,
	}); err != nil || outcome.Status != HashDeltaApplied {
		t.Fatalf("the record = (%+v, %v)", outcome, err)
	}
	if outcome, err := server.backend.ApplyHashDelta(ctx, HashDeltaWrite{
		Key: key, HeaderField: noDataHeaderField, ExpectedDigest: HeaderDigest([]byte("header-1")), Header: []byte("header-2"),
		Del: []string{"g:a", "g:b"}, TTL: time.Minute,
	}); err != nil || outcome.Status != HashDeltaApplied {
		t.Fatalf("the write emptying it = (%+v, %v)", outcome, err)
	}
	if after := server.client.HGetAll(ctx, key).Val(); !reflect.DeepEqual(after, map[string]string{noDataHeaderField: "header-2"}) {
		t.Fatalf("the emptied record holds %v, want its header alone", after)
	}
}
