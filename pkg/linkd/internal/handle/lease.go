// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package handle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	redis "github.com/redis/go-redis/v9"
)

const (
	defaultLeaseKeyPrefix = "linkd:handle:lease"
	leaseRenewScript      = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) else return 0 end`
	leaseReleaseScript    = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
)

type leaseRedisClient interface {
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Eval(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd
}

// RedisLeaseManager 使用 Redis SET NX PX + compare-token Lua 实现按 (bk_tenant_id, alert_id) 隔离的分布式租约。
type RedisLeaseManager struct {
	client    leaseRedisClient
	keyPrefix string
}

// NewRedisLeaseManager 构造 Redis 分布式告警租约管理器。
func NewRedisLeaseManager(client redis.UniversalClient, keyPrefix string) (*RedisLeaseManager, error) {
	if client == nil {
		return nil, fmt.Errorf("handle lease: redis client must not be nil")
	}
	if strings.TrimSpace(keyPrefix) == "" {
		keyPrefix = defaultLeaseKeyPrefix
	}
	return &RedisLeaseManager{client: client, keyPrefix: keyPrefix}, nil
}

// Acquire 抢占指定租户下某条告警的互斥租约。
func (m *RedisLeaseManager) Acquire(ctx context.Context, tenantID, alertID string, ttl time.Duration) (Lease, error) {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(alertID) == "" || ttl <= 0 {
		return Lease{}, ErrInvalidInput
	}
	token, err := randomLeaseToken()
	if err != nil {
		return Lease{}, fmt.Errorf("generate handle lease token: %w", err)
	}
	key := m.keyPrefix + ":" + tenantID + ":" + alertID
	acquired, err := m.client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return Lease{}, fmt.Errorf("acquire handle redis lease: %w", err)
	}
	if !acquired {
		return Lease{}, ErrLeaseBusy
	}
	return Lease{Key: key, Token: token}, nil
}

// Renew 仅允许当前 token 续租，防止误续其他持有者的租约。
func (m *RedisLeaseManager) Renew(ctx context.Context, lease Lease, ttl time.Duration) error {
	if lease.Key == "" || lease.Token == "" || ttl <= 0 {
		return ErrInvalidInput
	}
	res, err := m.client.Eval(ctx, leaseRenewScript, []string{lease.Key}, lease.Token, ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("renew handle redis lease: %w", err)
	}
	if res != 1 {
		return ErrLeaseLost
	}
	return nil
}

// Release 仅释放 token 匹配的租约，防止误删已过期并被新持有者抢占的锁。
func (m *RedisLeaseManager) Release(ctx context.Context, lease Lease) error {
	if lease.Key == "" || lease.Token == "" {
		return ErrInvalidInput
	}
	res, err := m.client.Eval(ctx, leaseReleaseScript, []string{lease.Key}, lease.Token).Int64()
	if err != nil {
		return fmt.Errorf("release handle redis lease: %w", err)
	}
	if res != 1 {
		return ErrLeaseLost
	}
	return nil
}

type memLeaseEntry struct {
	token     string
	expiresAt time.Time
}

// MemoryLeaseManager 提供进程内并发安全且支持 TTL 过期的租约实现，用于测试与单机运行。
type MemoryLeaseManager struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]memLeaseEntry
}

// NewMemoryLeaseManager 构造 MemoryLeaseManager，now 为 nil 时使用系统 UTC 时钟。
func NewMemoryLeaseManager(now func() time.Time) *MemoryLeaseManager {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &MemoryLeaseManager{
		now:     now,
		entries: make(map[string]memLeaseEntry),
	}
}

// Acquire 抢占租户告警租约；若前一次租约已过期则允许接管。
func (m *MemoryLeaseManager) Acquire(ctx context.Context, tenantID, alertID string, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(alertID) == "" || ttl <= 0 {
		return Lease{}, ErrInvalidInput
	}
	token, err := randomLeaseToken()
	if err != nil {
		return Lease{}, err
	}
	key := defaultLeaseKeyPrefix + ":" + tenantID + ":" + alertID
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.entries[key]; ok && existing.expiresAt.After(now) {
		return Lease{}, ErrLeaseBusy
	}
	m.entries[key] = memLeaseEntry{token: token, expiresAt: now.Add(ttl)}
	return Lease{Key: key, Token: token}, nil
}

// Renew 仅当 token 匹配且尚未过期时延长租约。
func (m *MemoryLeaseManager) Renew(ctx context.Context, lease Lease, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if lease.Key == "" || lease.Token == "" || ttl <= 0 {
		return ErrInvalidInput
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.entries[lease.Key]
	if !ok || existing.token != lease.Token || !existing.expiresAt.After(now) {
		return ErrLeaseLost
	}
	existing.expiresAt = now.Add(ttl)
	m.entries[lease.Key] = existing
	return nil
}

// Release 仅释放 token 匹配的租约。
func (m *MemoryLeaseManager) Release(ctx context.Context, lease Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if lease.Key == "" || lease.Token == "" {
		return ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.entries[lease.Key]
	if !ok || existing.token != lease.Token {
		return ErrLeaseLost
	}
	delete(m.entries, lease.Key)
	return nil
}

func randomLeaseToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

var (
	_ LeaseManager = (*RedisLeaseManager)(nil)
	_ LeaseManager = (*MemoryLeaseManager)(nil)
)
