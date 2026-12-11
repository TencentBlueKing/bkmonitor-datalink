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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/handle"
)

var (
	_ TriggerEmitter = (*MemoryTriggerEmitter)(nil)
	_ TriggerEmitter = (*RedisStreamTriggerEmitter)(nil)
)

// MemoryTriggerEmitter 是并发安全的内存版触发发射器，用于单元测试与离线集成验证。
type MemoryTriggerEmitter struct {
	mu       sync.Mutex
	triggers []handle.TriggerRequest
	hook     func(ctx context.Context, req handle.TriggerRequest) error
}

// NewMemoryTriggerEmitter 构造空的内存触发发射器。
func NewMemoryTriggerEmitter() *MemoryTriggerEmitter {
	return &MemoryTriggerEmitter{}
}

// WithHook 注入可选回调（例如在测试中直连 handle.Orchestrator.HandleTrigger 或注入故障）。
func (m *MemoryTriggerEmitter) WithHook(fn func(ctx context.Context, req handle.TriggerRequest) error) *MemoryTriggerEmitter {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = fn
	return m
}

// EmitTrigger 记录处置触发请求；若注入了回调钩子则先执行回调。
func (m *MemoryTriggerEmitter) EmitTrigger(ctx context.Context, req handle.TriggerRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateTriggerRequest(req); err != nil {
		return err
	}
	m.mu.Lock()
	hook := m.hook
	m.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return err
		}
	}

	m.mu.Lock()
	m.triggers = append(m.triggers, req)
	m.mu.Unlock()
	return nil
}

// Triggers 返回已发射触发请求的深拷贝快照。
func (m *MemoryTriggerEmitter) Triggers() []handle.TriggerRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.triggers)
}

// Reset 清空已记录的触发请求。
func (m *MemoryTriggerEmitter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.triggers = nil
}

// streamAddClient 收窄对 go-redis XAdd 的依赖，便于单元测试验证精确 Stream 字段格式。
type streamAddClient interface {
	XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd
}

// RedisStreamTriggerEmitter 将 handle.TriggerRequest 按与 handle.StreamConsumer 完全一致的格式
// 写入 Redis Stream（默认 linkd:handle:triggers）。
type RedisStreamTriggerEmitter struct {
	client streamAddClient
	stream string
	maxLen int64
}

// NewRedisStreamTriggerEmitter 构造 Redis Stream 触发发射器。
// stream 为空时默认写入 "linkd:handle:triggers"；maxLen > 0 时启用近似长度裁剪（MAXLEN ~ maxLen）。
func NewRedisStreamTriggerEmitter(client redis.UniversalClient, stream string, maxLen int64) (*RedisStreamTriggerEmitter, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: redis client must not be nil", ErrInvalidInput)
	}
	return newRedisStreamTriggerEmitter(client, stream, maxLen), nil
}

func newRedisStreamTriggerEmitter(client streamAddClient, stream string, maxLen int64) *RedisStreamTriggerEmitter {
	name := strings.TrimSpace(stream)
	if name == "" {
		name = DefaultTriggerStream
	}
	return &RedisStreamTriggerEmitter{
		client: client,
		stream: name,
		maxLen: maxLen,
	}
}

// Stream 返回目标 Redis Stream 名称。
func (e *RedisStreamTriggerEmitter) Stream() string {
	return e.stream
}

// EmitTrigger 将 TriggerRequest 编码为 JSON body 并附带标准平铺字段写入 Redis Stream，
// 与 handle.StreamConsumer.decodeStreamTrigger 保持 100% 线缆兼容。
func (e *RedisStreamTriggerEmitter) EmitTrigger(ctx context.Context, req handle.TriggerRequest) error {
	if err := validateTriggerRequest(req); err != nil {
		return err
	}
	if req.EvaluatedAt.IsZero() {
		req.EvaluatedAt = time.Now().UTC()
	} else {
		req.EvaluatedAt = req.EvaluatedAt.UTC()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal handle trigger: %w", err)
	}
	values := map[string]any{
		"body":           string(body),
		"bk_tenant_id":   req.BKTenantID,
		"linkd_alert_id": req.AlertID,
		"action_id":      req.ActionID,
		"trigger_cause":  string(req.TriggerCause),
		"evaluated_at":   req.EvaluatedAt.Format(time.RFC3339Nano),
	}
	args := &redis.XAddArgs{
		Stream: e.stream,
		Values: values,
	}
	if e.maxLen > 0 {
		args.MaxLen = e.maxLen
		args.Approx = true
	}
	if err := e.client.XAdd(ctx, args).Err(); err != nil {
		return fmt.Errorf("emit trigger to stream %q: %w", e.stream, err)
	}
	return nil
}

func validateTriggerRequest(req handle.TriggerRequest) error {
	if strings.TrimSpace(req.BKTenantID) == "" || strings.TrimSpace(req.AlertID) == "" || strings.TrimSpace(req.ActionID) == "" {
		return fmt.Errorf("%w: trigger requires bk_tenant_id, alert_id and action_id", ErrInvalidInput)
	}
	return nil
}
