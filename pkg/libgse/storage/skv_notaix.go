// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build !aix
// +build !aix

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elastic/beats/libbeat/logp"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
)

var metricStorageFlushFailedTotal = monitoring.NewInt("storage_flush_failed_total")

// LocalStorage 基于 BoltDB 的带缓存本地持久化存储。
type LocalStorage struct {
	path   string
	store  *KVStore
	cancel context.CancelFunc

	// skv 底层使用 boltdb 存储，使用内存缓存聚合写入并周期性批量刷盘。
	cacheMutex sync.Mutex
	cache      map[string]string // key <--> value

	// flush 控制与停机排空
	flushIntervalNano atomic.Int64
	flushMu           sync.Mutex
	flushWg           sync.WaitGroup
	closeOnce         sync.Once
	closeErr          error
}

// NewLocalStorage 创建并启动本地持久化存储。
func NewLocalStorage(path string) (*LocalStorage, error) {
	parentDirs := filepath.Dir(path)
	if _, err := os.Stat(parentDirs); err != nil {
		if !os.IsExist(err) {
			if mkErr := os.MkdirAll(parentDirs, 0o755); mkErr != nil {
				return nil, mkErr
			}
		}
	}

	local, err := Open(path)
	if err != nil {
		// Do not construct a LocalStorage (and its flush goroutine) when the
		// underlying database could not be opened; a periodic Flush on a nil
		// store would panic after the caller has already handled the error.
		return nil, err
	}

	s := &LocalStorage{
		store: local,
		path:  path,
		cache: make(map[string]string),
	}
	s.flushIntervalNano.Store(int64(1 * time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.flushWg.Add(1)
	go s.flushLoop(ctx)

	return s, nil
}

func (cli *LocalStorage) flushLoop(ctx context.Context) {
	defer cli.flushWg.Done()

	interval := time.Duration(cli.flushIntervalNano.Load())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			current := time.Duration(cli.flushIntervalNano.Load())
			if interval != current && current > 0 {
				interval = current
				ticker.Stop()
				ticker = time.NewTicker(interval)
			}
			_ = cli.Flush()
		case <-ctx.Done():
			return
		}
	}
}

// SetFlushInterval : set flush interval
func (cli *LocalStorage) SetFlushInterval(interval time.Duration) {
	if interval > 1*time.Second && time.Duration(cli.flushIntervalNano.Load()) != interval {
		cli.flushIntervalNano.Store(int64(interval))
	}
}

// Close 先停止并等待后台刷盘协程彻底退出，再执行终次 Flush 验错并关闭 BoltDB。
func (cli *LocalStorage) Close() error {
	cli.closeOnce.Do(func() {
		if cli.cancel != nil {
			cli.cancel()
		}
		cli.flushWg.Wait()

		flushErr := cli.Flush()
		var storeErr error
		if cli.store != nil {
			storeErr = cli.store.Close()
		}
		cli.closeErr = errors.Join(flushErr, storeErr)
	})
	return cli.closeErr
}

// Set : set value
func (cli *LocalStorage) Set(key, value string, expire time.Duration) error {
	cli.cacheMutex.Lock()
	defer cli.cacheMutex.Unlock()

	cli.cache[key] = value
	return nil
}

// Get : get value
func (cli *LocalStorage) Get(key string) (val string, err error) {
	cli.cacheMutex.Lock()
	defer cli.cacheMutex.Unlock()

	if val, ok := cli.cache[key]; ok {
		if val == "" {
			return "", ErrNotFound
		}
		return val, nil
	}

	val, err = cli.store.Get(key)
	if errors.Is(err, ErrKeyNotFound) {
		err = ErrNotFound
	}
	return val, err
}

// List : list value with prefix
func (cli *LocalStorage) List(prefix string) (values map[string]string, err error) {
	cli.cacheMutex.Lock()
	defer cli.cacheMutex.Unlock()

	values, err = cli.store.List(prefix)

	for k, v := range cli.cache {
		if strings.HasPrefix(k, prefix) {
			if v == "" {
				delete(values, k)
			} else {
				values[k] = v
			}
		}
	}

	return values, err
}

// Del : delete key
func (cli *LocalStorage) Del(key string) error {
	cli.cacheMutex.Lock()
	defer cli.cacheMutex.Unlock()

	cli.cache[key] = ""
	return nil
}

// Destroy remove db files
func (cli *LocalStorage) Destroy() error {
	closeErr := cli.Close()
	removeErr := os.RemoveAll(cli.path)
	return errors.Join(closeErr, removeErr)
}

// Flush 将缓存脏数据原子提交到 BoltDB：仅在提交成功时清理未被覆盖的已提交键；
// 若提交失败则完整保留脏数据等待重试，累加失败指标并向上返回错误。
func (cli *LocalStorage) Flush() error {
	cli.flushMu.Lock()
	defer cli.flushMu.Unlock()

	cli.cacheMutex.Lock()
	if len(cli.cache) == 0 {
		cli.cacheMutex.Unlock()
		return nil
	}
	snapshot := make(map[string]string, len(cli.cache))
	for k, v := range cli.cache {
		snapshot[k] = v
	}
	cli.cacheMutex.Unlock()

	if err := cli.store.BulkPut(snapshot); err != nil {
		metricStorageFlushFailedTotal.Add(1)
		logp.Err("local storage flush failed (%d keys kept dirty): %v", len(snapshot), err)
		return err
	}

	cli.cacheMutex.Lock()
	for k, flushedVal := range snapshot {
		if curVal, ok := cli.cache[k]; ok && curVal == flushedVal {
			delete(cli.cache, k)
		}
	}
	cli.cacheMutex.Unlock()
	return nil
}
