// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package redis

import (
	"context"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	goRedis "github.com/go-redis/redis/v8"
)

const (
	idsTestBase   = "bkmonitorv3:unify-query"
	idsTestPrefix = idsTestBase + ":data:storage:"
	idsTestValue  = `{"address":"http://127.0.0.1:8086","type":"influxdb"}`
)

// storageIDsFixture 按生产接线造状态：写方先 SET 再向频道发布全量 storage_ids，
// UQ 先订阅再读取；SCAN 次数在 Redis 一侧计数。
type storageIDsFixture struct {
	t      *testing.T
	mr     *miniredis.Miniredis
	client *goRedis.Client
	sc     *StorageClient
	scans  atomic.Int64
	watch  <-chan any
	cancel context.CancelFunc
}

func newStorageIDsFixture(t *testing.T) *storageIDsFixture {
	t.Helper()
	f := &storageIDsFixture{t: t, mr: miniredis.RunT(t)}
	f.countScans()
	f.client = goRedis.NewClient(&goRedis.Options{Addr: f.mr.Addr()})
	t.Cleanup(func() { _ = f.client.Close() })
	f.sc = NewStorageClient(f.client, idsTestBase)
	return f
}

// countScans 在 Redis 一侧计 SCAN；miniredis 重启会换掉 server，需要重新挂。
func (f *storageIDsFixture) countScans() {
	f.mr.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "SCAN" {
			f.scans.Add(1)
		}
		return false
	})
}

func (f *storageIDsFixture) subscribe() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.t.Cleanup(cancel)
	watch, err := f.sc.WatchStorageInfo(ctx)
	if err != nil {
		f.t.Fatalf("subscribe: %v", err)
	}
	f.watch = watch
}

// publish 发布一条通知，并等到订阅转交给消费者，此时通知已被记下。
func (f *storageIDsFixture) publish(payload string) {
	f.t.Helper()
	if err := f.client.Publish(context.Background(), f.sc.GetStorageChannel(), payload).Err(); err != nil {
		f.t.Fatalf("publish: %v", err)
	}
	f.awaitSignal()
}

func (f *storageIDsFixture) awaitSignal() {
	f.t.Helper()
	select {
	case _, ok := <-f.watch:
		if !ok {
			f.t.Fatal("watch closed")
		}
	case <-time.After(3 * time.Second):
		f.t.Fatal("no reload signal")
	}
}

// read 返回本次读取得到的 ID 和期间 Redis 收到的 SCAN 次数。
func (f *storageIDsFixture) read() ([]string, int64) {
	f.t.Helper()
	before := f.scans.Load()
	infos, err := f.sc.GetStorageInfo(context.Background())
	if err != nil {
		f.t.Fatalf("GetStorageInfo: %v", err)
	}
	ids := make([]string, 0, len(infos))
	for id := range infos {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, f.scans.Load() - before
}

func (f *storageIDsFixture) expect(step string, wantIDs []string, wantScan bool) {
	f.t.Helper()
	ids, scans := f.read()
	if (scans > 0) != wantScan || len(ids) != len(wantIDs) {
		f.t.Fatalf("%s: got ids %v with %d SCAN, want ids %v, scan=%v", step, ids, scans, wantIDs, wantScan)
	}
	for i := range ids {
		if ids[i] != wantIDs[i] {
			f.t.Fatalf("%s: got ids %v, want %v", step, ids, wantIDs)
		}
	}
}

func TestStorageReadUsesNotifiedIDs(t *testing.T) {
	f := newStorageIDsFixture(t)
	f.mr.Set(idsTestPrefix+"1", idsTestValue)
	f.mr.Set(idsTestPrefix+"2", idsTestValue)
	f.subscribe()
	f.expect("first read after subscribe", []string{"1", "2"}, true)
	f.expect("periodic reconcile without notification", []string{"1", "2"}, false)

	// metadata 的写法：cluster_id 是整数，集合为全量。
	f.mr.Set(idsTestPrefix+"3", idsTestValue)
	f.mr.Del(idsTestPrefix + "1")
	f.publish(`{"storage_ids": [2, 3], "timestamp": 1765800000.5}`)
	f.expect("notified add and delete", []string{"2", "3"}, false)

	// 字符串 ID 同样可用；集合外的 key 即使还在库里也按已删除处理。
	f.mr.Set(idsTestPrefix+"es_1", idsTestValue)
	f.publish(`{"storage_ids": ["es_1", 3], "timestamp": 1765800001}`)
	f.expect("string ids", []string{"3", "es_1"}, false)

	f.publish(`{"storage_ids": [], "timestamp": 1765800002}`)
	f.expect("writer confirms no storage", []string{}, false)
}

func TestStorageReadFallsBackToScan(t *testing.T) {
	t.Run("no subscription", func(t *testing.T) {
		f := newStorageIDsFixture(t)
		f.mr.Set(idsTestPrefix+"1", idsTestValue)
		f.expect("first", []string{"1"}, true)
		f.expect("second", []string{"1"}, true)
	})

	for name, payload := range map[string]string{
		"plain text":         "test change",
		"no timestamp":       `{"storage_ids": [1]}`,
		"no ids":             `{"timestamp": 1765800000}`,
		"fractional id":      `{"storage_ids": [1.5], "timestamp": 1765800000}`,
		"negative id":        `{"storage_ids": [-1], "timestamp": 1765800000}`,
		"empty string id":    `{"storage_ids": [""], "timestamp": 1765800000}`,
		"object id":          `{"storage_ids": [{"id": 1}], "timestamp": 1765800000}`,
		"single record body": idsTestValue,
	} {
		t.Run("unrecognized "+name, func(t *testing.T) {
			f := newStorageIDsFixture(t)
			f.mr.Set(idsTestPrefix+"1", idsTestValue)
			f.subscribe()
			f.expect("initial", []string{"1"}, true)
			f.mr.Set(idsTestPrefix+"2", idsTestValue)
			f.publish(payload)
			f.expect("after unrecognized notification", []string{"1", "2"}, true)
			f.expect("ids from that scan", []string{"1", "2"}, false)
		})
	}

	t.Run("older notification naming a different set", func(t *testing.T) {
		f := newStorageIDsFixture(t)
		f.mr.Set(idsTestPrefix+"1", idsTestValue)
		f.mr.Set(idsTestPrefix+"2", idsTestValue)
		f.subscribe()
		f.publish(`{"storage_ids": [1, 2], "timestamp": 200}`)
		f.expect("newer", []string{"1", "2"}, true) // 订阅后的首次读取仍要扫描
		f.publish(`{"storage_ids": [1, 2], "timestamp": 200}`)
		f.expect("duplicate from a second subscription", []string{"1", "2"}, false)
		f.publish(`{"storage_ids": [1], "timestamp": 100}`)
		f.expect("older and different", []string{"1", "2"}, true)
	})

	t.Run("key written without notification", func(t *testing.T) {
		f := newStorageIDsFixture(t)
		now := time.Unix(1765800000, 0)
		f.sc.ids.now = func() time.Time { return now }
		f.mr.Set(idsTestPrefix+"1", idsTestValue)
		f.subscribe()
		f.expect("initial", []string{"1"}, true)
		// 写方先单独登记集群、等下一轮全量刷新再通知。
		f.mr.Set(idsTestPrefix+"2", idsTestValue)
		now = now.Add(storageFullScanInterval - time.Second)
		f.expect("before the fallback period", []string{"1"}, false)
		now = now.Add(time.Second)
		f.expect("fallback period reached", []string{"1", "2"}, true)
		f.expect("the other consumer in the same period", []string{"1", "2"}, false)
	})

	t.Run("resubscribed after reconnect", func(t *testing.T) {
		f := newStorageIDsFixture(t)
		f.mr.Set(idsTestPrefix+"1", idsTestValue)
		f.subscribe()
		f.expect("initial", []string{"1"}, true)
		// 断线期间的通知丢失：重启 Redis 后写入新集群，客户端自动重连并重新订阅。
		f.mr.Close()
		if err := f.mr.Restart(); err != nil {
			t.Fatalf("restart: %v", err)
		}
		f.countScans()
		f.mr.Set(idsTestPrefix+"2", idsTestValue)
		f.awaitSignal()
		f.expect("after resubscribe", []string{"1", "2"}, true)
		f.expect("ids from that scan", []string{"1", "2"}, false)
	})

	t.Run("subscription closed", func(t *testing.T) {
		f := newStorageIDsFixture(t)
		f.mr.Set(idsTestPrefix+"1", idsTestValue)
		f.subscribe()
		f.expect("initial", []string{"1"}, true)
		f.cancel()
		select {
		case _, ok := <-f.watch:
			if ok {
				t.Fatal("expected the watch to close")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("watch did not close")
		}
		f.expect("no live subscription", []string{"1"}, true)
	})
}

func TestStorageReadPeriodicScanFailureRetries(t *testing.T) {
	f := newStorageIDsFixture(t)
	now := time.Unix(1765800000, 0)
	f.sc.ids.now = func() time.Time { return now }
	f.mr.Set(idsTestPrefix+"1", idsTestValue)
	f.subscribe()
	f.expect("initial", []string{"1"}, true)
	now = now.Add(storageFullScanInterval)
	var fail atomic.Bool
	fail.Store(true)
	f.mr.Server().SetPreHook(func(peer *server.Peer, command string, _ ...string) bool {
		if command == "SCAN" {
			f.scans.Add(1)
			if fail.Load() {
				peer.WriteError("ERR scan failed")
				return true
			}
		}
		return false
	})
	if _, err := f.sc.GetStorageInfo(context.Background()); err == nil {
		t.Fatal("a failed scan must fail the read")
	}
	fail.Store(false)
	f.expect("retry after failed periodic scan", []string{"1"}, true)
}
