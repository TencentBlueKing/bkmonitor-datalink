// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package pipelinev2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	redis "github.com/redis/go-redis/v9"
)

var _ WindowState = (*RedisWindowState)(nil)

const (
	defaultRedisKeyPrefix   = "linkd:v2"
	defaultRedisOpTimeout   = 3 * time.Second
	debounceTTLGraceMillis  = 60000
	aggregateTTLGraceMillis = 60000
)

// RedisWindowState 使用 go-redis/v9 与原子 Lua 脚本在 Redis 中维护按租户隔离的防抖滑窗与聚合选主状态。
type RedisWindowState struct {
	client    redis.Scripter
	keyPrefix string
	opTimeout time.Duration
}

// NewRedisWindowState 构造基于 Redis 原子 Lua 的 WindowState 实现。
// prefix 为空时默认使用 "linkd:v2"，租户隔离哈希标签由内部自动追加。
func NewRedisWindowState(client redis.UniversalClient, prefix string) (*RedisWindowState, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: redis client must not be nil", ErrInvalidInput)
	}
	return newRedisWindowState(client, prefix), nil
}

func newRedisWindowState(client redis.Scripter, prefix string) *RedisWindowState {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = defaultRedisKeyPrefix
	}
	return &RedisWindowState{
		client:    client,
		keyPrefix: p,
		opTimeout: defaultRedisOpTimeout,
	}
}

func (r *RedisWindowState) tenantBase(tenantID string) string {
	return r.keyPrefix + ":{" + stableDigest("tenant", tenantID) + "}"
}

func (r *RedisWindowState) debounceKeys(req DebounceRequest) (windowKey, indexKey string) {
	base := r.tenantBase(req.TenantID)
	subject := stableDigest("subject", req.SourceID, req.Fingerprint)
	winID := stableDigest("debounce", req.PolicyID, strconv.FormatInt(req.PolicyVersion, 10), req.RuleID, subject)
	return base + ":debounce:" + subject + ":" + winID, base + ":debounce-idx:" + subject
}

func (r *RedisWindowState) debounceClearKeys(tenantID, sourceID, fingerprint string) (indexKey, keyPrefix string) {
	base := r.tenantBase(tenantID)
	subject := stableDigest("subject", sourceID, fingerprint)
	return base + ":debounce-idx:" + subject, base + ":debounce:" + subject + ":"
}

func (r *RedisWindowState) aggregateKey(req AggregateElectRequest) string {
	base := r.tenantBase(req.TenantID)
	aggID := stableDigest("aggregate", req.PolicyID, strconv.FormatInt(req.PolicyVersion, 10), req.RuleID, req.GroupKey)
	return base + ":agg:" + aggID
}

// RecordDebounce 通过单次 Lua 脚本原子完成过期裁剪、成员上限检查、EventID 去重写入、闭区间计数与 TTL 续期。
func (r *RedisWindowState) RecordDebounce(ctx context.Context, req DebounceRequest) (DebounceResult, error) {
	if err := req.Validate(); err != nil {
		return DebounceResult{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, r.opTimeout)
	defer cancel()

	windowKey, indexKey := r.debounceKeys(req)
	atMS := req.At.UTC().UnixMilli()
	windowMS := req.Window.Milliseconds()
	ttlMS := windowMS + debounceTTLGraceMillis

	raw, err := recordDebounceLua.Run(
		runCtx,
		r.client,
		[]string{windowKey, indexKey},
		req.EventID,
		atMS,
		windowMS,
		req.Threshold,
		MaxDebounceWindowMembers,
		ttlMS,
	).Slice()
	if err != nil {
		return DebounceResult{}, fmt.Errorf("redis record debounce: %w", err)
	}
	if len(raw) < 2 {
		return DebounceResult{}, ErrWindowState
	}
	status, ok := raw[0].(string)
	if !ok {
		return DebounceResult{}, ErrWindowState
	}
	switch status {
	case "budget":
		return DebounceResult{}, ErrWindowBudget
	case "state":
		return DebounceResult{}, ErrWindowState
	case "ok":
		count, ok := toInt64Value(raw[1])
		if !ok || count < 0 {
			return DebounceResult{}, ErrWindowState
		}
		return DebounceResult{
			Count:     int(count),
			Threshold: req.Threshold,
			Allowed:   int(count) >= req.Threshold,
		}, nil
	default:
		return DebounceResult{}, ErrWindowState
	}
}

// ClearDebounce 原子清理同租户同来源同指纹下的全部防抖窗口键与反向索引，绝不使用 KEYS 扫描。
func (r *RedisWindowState) ClearDebounce(ctx context.Context, tenantID, sourceID, fingerprint string) error {
	if tenantID == "" || sourceID == "" || fingerprint == "" {
		return fmt.Errorf("%w: tenant, source and fingerprint are required", ErrInvalidInput)
	}
	runCtx, cancel := context.WithTimeout(ctx, r.opTimeout)
	defer cancel()

	indexKey, prefix := r.debounceClearKeys(tenantID, sourceID, fingerprint)
	res, err := clearDebounceLua.Run(runCtx, r.client, []string{indexKey}, prefix).Text()
	if err != nil {
		return fmt.Errorf("redis clear debounce: %w", err)
	}
	if res != "ok" {
		return ErrWindowState
	}
	return nil
}

// ElectAggregatePrimary 通过单次 Lua 脚本在时间窗内原子选主，保证并发到达时仅首个有效告警胜出。
func (r *RedisWindowState) ElectAggregatePrimary(ctx context.Context, req AggregateElectRequest) (AggregateElectResult, error) {
	if err := req.Validate(); err != nil {
		return AggregateElectResult{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, r.opTimeout)
	defer cancel()

	key := r.aggregateKey(req)
	atMS := req.At.UTC().UnixMilli()
	windowMS := req.Window.Milliseconds()
	ttlMS := windowMS + aggregateTTLGraceMillis

	raw, err := electAggregateLua.Run(
		runCtx,
		r.client,
		[]string{key},
		req.AlertID,
		atMS,
		windowMS,
		ttlMS,
	).Slice()
	if err != nil {
		return AggregateElectResult{}, fmt.Errorf("redis elect aggregate primary: %w", err)
	}
	if len(raw) < 2 {
		return AggregateElectResult{}, ErrWindowState
	}
	isPrimaryInt, ok1 := toInt64Value(raw[0])
	primaryID, ok2 := raw[1].(string)
	if !ok1 || !ok2 || primaryID == "" {
		return AggregateElectResult{}, ErrWindowState
	}
	return AggregateElectResult{
		IsPrimary:      isPrimaryInt == 1,
		PrimaryAlertID: primaryID,
	}, nil
}

// InvalidateAggregatePrimary 仅在当前选主值仍匹配 expectedPrimaryID 时原子删除选主键。
func (r *RedisWindowState) InvalidateAggregatePrimary(ctx context.Context, req AggregateElectRequest, expectedPrimaryID string) error {
	if expectedPrimaryID == "" {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, r.opTimeout)
	defer cancel()

	key := r.aggregateKey(req)
	if _, err := invalidateAggregateLua.Run(runCtx, r.client, []string{key}, expectedPrimaryID).Int(); err != nil {
		return fmt.Errorf("redis invalidate aggregate primary: %w", err)
	}
	return nil
}

// recordDebounceLua 原子维护 [at-window, at] 闭区间防抖滑窗与反向索引。
// 键类型检查先于任何修改，避免脏键被误覆盖；反向索引 TTL 只增不减，防止短窗口缩短长窗口索引。
var recordDebounceLua = redis.NewScript(`
local wt = redis.call('TYPE', KEYS[1]).ok
if wt ~= 'none' and wt ~= 'zset' then return {'state', 0} end
local it = redis.call('TYPE', KEYS[2]).ok
if it ~= 'none' and it ~= 'set' then return {'state', 0} end

local eventID = ARGV[1]
local atMS = tonumber(ARGV[2])
local windowMS = tonumber(ARGV[3])
local maxMembers = tonumber(ARGV[5])
local ttlMS = tonumber(ARGV[6])

local existing = redis.call('ZSCORE', KEYS[1], eventID)
if existing then
	atMS = tonumber(existing)
end
local minMS = atMS - windowMS
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', '(' .. tostring(minMS))
if not existing then
	if redis.call('ZCARD', KEYS[1]) >= maxMembers then
		return {'budget', 0}
	end
	redis.call('ZADD', KEYS[1], 'NX', atMS, eventID)
end
local count = redis.call('ZCOUNT', KEYS[1], minMS, atMS)
redis.call('PEXPIRE', KEYS[1], ttlMS)
redis.call('SADD', KEYS[2], KEYS[1])
local oldTTL = redis.call('PTTL', KEYS[2])
if oldTTL < ttlMS then
	redis.call('PEXPIRE', KEYS[2], ttlMS)
end
return {'ok', count}
`)

// clearDebounceLua 校验反向索引中的每个键都属于目标前缀后再批量删除，杜绝跨租户误删。
var clearDebounceLua = redis.NewScript(`
local it = redis.call('TYPE', KEYS[1]).ok
if it == 'none' then return 'ok' end
if it ~= 'set' then return 'state' end
local prefix = ARGV[1]
local members = redis.call('SMEMBERS', KEYS[1])
for _, k in ipairs(members) do
	if string.sub(k, 1, string.len(prefix)) ~= prefix then
		return 'state'
	end
end
for _, k in ipairs(members) do
	redis.call('DEL', k)
end
redis.call('DEL', KEYS[1])
return 'ok'
`)

// electAggregateLua 在 [elected_at, elected_at + window] 内保留原主，超时或不存在则原子选举新主。
var electAggregateLua = redis.NewScript(`
local kt = redis.call('TYPE', KEYS[1]).ok
if kt ~= 'none' and kt ~= 'hash' then return {0, ''} end

local alertID = ARGV[1]
local atMS = tonumber(ARGV[2])
local windowMS = tonumber(ARGV[3])
local ttlMS = tonumber(ARGV[4])

local primaryID = redis.call('HGET', KEYS[1], 'primary_id')
local electedAt = tonumber(redis.call('HGET', KEYS[1], 'elected_at_ms') or '-1')
if primaryID and primaryID ~= '' and electedAt >= 0 then
	if (atMS - electedAt) <= windowMS then
		if primaryID == alertID then
			return {1, primaryID}
		end
		return {0, primaryID}
	end
end

redis.call('HSET', KEYS[1], 'primary_id', alertID, 'elected_at_ms', atMS)
redis.call('PEXPIRE', KEYS[1], ttlMS)
return {1, alertID}
`)

// invalidateAggregateLua CAS 清除失效主告警的选主记录。
var invalidateAggregateLua = redis.NewScript(`
local kt = redis.call('TYPE', KEYS[1]).ok
if kt ~= 'hash' then return 0 end
if redis.call('HGET', KEYS[1], 'primary_id') == ARGV[1] then
	redis.call('DEL', KEYS[1])
	return 1
end
return 0
`)

func stableDigest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func toInt64Value(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case string:
		parsed, err := strconv.ParseInt(n, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}
