// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	// CollectionRecords 保存策略当前状态指针（revision / published / pending）。
	CollectionRecords = "records"
	// CollectionReleases 保存不可变冻结 Release 快照。
	CollectionReleases = "releases"
	// CollectionOps 保存按 operation_id 去重的幂等操作记录。
	CollectionOps = "ops"
)

// DocumentStore 定义策略发布所需的单对象 create-only/CAS 读写与前缀游标分页接口。
// 不依赖跨文档分布式事务；中间状态由 Service 通过 Pending 恢复语义保证最终一致。
type DocumentStore interface {
	Get(ctx context.Context, collection, id string) (payload json.RawMessage, casToken string, err error)
	Put(ctx context.Context, collection, id, expectedCASToken string, payload json.RawMessage) error
	List(ctx context.Context, collection, prefix, after string, limit int) ([]json.RawMessage, error)
}

type memoryDoc struct {
	version int64
	payload json.RawMessage
}

// MemoryStore 是线程安全的内存 DocumentStore 实现，用于单元测试与本地 Dry-Run 装配。
type MemoryStore struct {
	mu   sync.RWMutex
	cols map[string]map[string]memoryDoc
}

// NewMemoryStore 创建一个空的内存策略存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		cols: map[string]map[string]memoryDoc{
			CollectionRecords:  make(map[string]memoryDoc),
			CollectionReleases: make(map[string]memoryDoc),
			CollectionOps:      make(map[string]memoryDoc),
		},
	}
}

func validateCollectionName(collection string) error {
	switch collection {
	case CollectionRecords, CollectionReleases, CollectionOps:
		return nil
	default:
		return fmt.Errorf("%w: invalid collection %q", ErrInvalid, collection)
	}
}

// Get 读取指定集合中的单个文档及其 CAS 版本令牌。
func (m *MemoryStore) Get(ctx context.Context, collection, id string) (json.RawMessage, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := validateCollectionName(collection); err != nil {
		return nil, "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	col := m.cols[collection]
	doc, ok := col[id]
	if !ok {
		return nil, "", ErrNotFound
	}
	cp := append(json.RawMessage(nil), doc.payload...)
	return cp, strconv.FormatInt(doc.version, 10), nil
}

// Put 执行 create-only（expectedCASToken==""）或条件 CAS 更新。
func (m *MemoryStore) Put(ctx context.Context, collection, id, expectedCASToken string, payload json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateCollectionName(collection); err != nil {
		return err
	}
	if id == "" || len(id) > 512 {
		return fmt.Errorf("%w: invalid document id length", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	col := m.cols[collection]
	existing, exists := col[id]
	if expectedCASToken == "" {
		if exists {
			return ErrConflict
		}
		col[id] = memoryDoc{
			version: 1,
			payload: append(json.RawMessage(nil), payload...),
		}
		return nil
	}
	if !exists {
		return ErrConflict
	}
	if strconv.FormatInt(existing.version, 10) != expectedCASToken {
		return ErrConflict
	}
	col[id] = memoryDoc{
		version: existing.version + 1,
		payload: append(json.RawMessage(nil), payload...),
	}
	return nil
}

// List 按字典序返回匹配 prefix 且严格大于 after 的有界文档切片。
func (m *MemoryStore) List(ctx context.Context, collection, prefix, after string, limit int) ([]json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateCollectionName(collection); err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxPageSize {
		return nil, fmt.Errorf("%w: limit must be 1..%d", ErrInvalid, MaxPageSize)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	col := m.cols[collection]
	keys := make([]string, 0, len(col))
	for k := range col {
		if strings.HasPrefix(k, prefix) && (after == "" || k > after) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]json.RawMessage, 0, len(keys))
	for _, k := range keys {
		out = append(out, append(json.RawMessage(nil), col[k].payload...))
	}
	return out, nil
}
