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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/config"
)

// TriggerHandler 消费单条处置触发消息，由 Orchestrator.HandleTrigger 实现。
type TriggerHandler func(ctx context.Context, req TriggerRequest) (TriggerResult, error)

// streamRedisClient 收窄 StreamConsumer 对 Redis 客户端的依赖，便于单元测试与 mock。
type streamRedisClient interface {
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
	XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd
	XAutoClaim(ctx context.Context, a *redis.XAutoClaimArgs) *redis.XAutoClaimCmd
}

// StreamConsumer 消费 linkd:handle:triggers Redis Stream，支持 Consumer Group、并发处理、ACK 与优雅退出。
type StreamConsumer struct {
	client       streamRedisClient
	cfg          config.HandleQueueConfig
	consumerName string
	handler      TriggerHandler
	logger       *slog.Logger
}

// NewStreamConsumer 创建 Redis Stream 处置触发消费者。
func NewStreamConsumer(
	client redis.UniversalClient,
	cfg config.HandleQueueConfig,
	consumerID string,
	handler TriggerHandler,
	logger *slog.Logger,
) (*StreamConsumer, error) {
	if client == nil {
		return nil, fmt.Errorf("handle stream consumer: redis client must not be nil")
	}
	return newStreamConsumer(client, cfg, consumerID, handler, logger)
}

func newStreamConsumer(
	client streamRedisClient,
	cfg config.HandleQueueConfig,
	consumerID string,
	handler TriggerHandler,
	logger *slog.Logger,
) (*StreamConsumer, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("handle stream consumer config: %w", err)
	}
	if handler == nil {
		return nil, fmt.Errorf("handle stream consumer: handler must not be nil")
	}
	if logger == nil {
		logger = slog.Default()
	}
	name := cfg.ConsumerPrefix
	if trimmed := strings.TrimSpace(consumerID); trimmed != "" {
		name = cfg.ConsumerPrefix + "-" + trimmed
	}
	return &StreamConsumer{
		client:       client,
		cfg:          cfg,
		consumerName: name,
		handler:      handler,
		logger:       logger,
	}, nil
}

// EnsureGroup 确保目标 Stream 与 Consumer Group 存在，已存在（BUSYGROUP）时幂等通过。
func (c *StreamConsumer) EnsureGroup(ctx context.Context) error {
	err := c.client.XGroupCreateMkStream(ctx, c.cfg.Stream, c.cfg.Group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create handle stream group: %w", err)
	}
	return nil
}

// Run 启动消费者主循环，直至 ctx 取消并等待全部在途消息完成处理与 ACK。
func (c *StreamConsumer) Run(ctx context.Context) error {
	if err := c.EnsureGroup(ctx); err != nil {
		return err
	}

	sem := make(chan struct{}, c.cfg.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		if ctx.Err() != nil {
			return nil
		}
		processed, err := c.consumeBatch(ctx, sem, &wg)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			c.logger.Warn("handle stream read failed",
				"module", "handle",
				"operation", "stream_read",
				"stream", c.cfg.Stream,
				"group", c.cfg.Group,
				"error", err,
			)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if processed == 0 {
			// 无新消息时尝试低频接管已超时的 PEL 空闲消息。
			_, _ = c.claimStaleBatch(ctx, sem, &wg)
		}
	}
}

// ConsumeOnce 执行单轮 XREADGROUP 拉取并等待本批消息处理完成，便于确定性测试。
func (c *StreamConsumer) ConsumeOnce(ctx context.Context) (int, error) {
	sem := make(chan struct{}, c.cfg.Concurrency)
	var wg sync.WaitGroup
	count, err := c.consumeBatch(ctx, sem, &wg)
	wg.Wait()
	return count, err
}

func (c *StreamConsumer) consumeBatch(ctx context.Context, sem chan struct{}, wg *sync.WaitGroup) (int, error) {
	streams, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    c.cfg.Group,
		Consumer: c.consumerName,
		Streams:  []string{c.cfg.Stream, ">"},
		Count:    int64(c.cfg.BatchSize),
		Block:    c.cfg.ReadBlock(),
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	total := 0
	for _, stream := range streams {
		for _, msg := range stream.Messages {
			if !c.dispatchMessage(ctx, msg, sem, wg) {
				return total, nil
			}
			total++
		}
	}
	return total, nil
}

func (c *StreamConsumer) claimStaleBatch(ctx context.Context, sem chan struct{}, wg *sync.WaitGroup) (int, error) {
	msgs, _, err := c.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   c.cfg.Stream,
		Group:    c.cfg.Group,
		Consumer: c.consumerName,
		MinIdle:  c.cfg.ClaimMinIdle(),
		Start:    "0-0",
		Count:    int64(c.cfg.BatchSize),
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	total := 0
	for _, msg := range msgs {
		if !c.dispatchMessage(ctx, msg, sem, wg) {
			return total, nil
		}
		total++
	}
	return total, nil
}

func (c *StreamConsumer) dispatchMessage(ctx context.Context, msg redis.XMessage, sem chan struct{}, wg *sync.WaitGroup) bool {
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	wg.Add(1)
	go func(m redis.XMessage) {
		defer wg.Done()
		defer func() { <-sem }()
		c.processMessage(ctx, m)
	}(msg)
	return true
}

func (c *StreamConsumer) processMessage(ctx context.Context, msg redis.XMessage) {
	req, err := decodeStreamTrigger(msg)
	if err != nil {
		// 无法解析的畸形消息属于永久错误：记录日志并 ACK，避免毒消息阻塞消费组。
		c.logger.Error("drop malformed handle trigger message",
			"module", "handle",
			"operation", "decode_trigger",
			"message_id", msg.ID,
			"error", err,
		)
		_ = c.client.XAck(context.WithoutCancel(ctx), c.cfg.Stream, c.cfg.Group, msg.ID).Err()
		return
	}

	_, err = c.handler(ctx, req)
	if err != nil {
		if isPermanentTriggerError(err) {
			c.logger.Error("permanent error handling trigger; acknowledging",
				"module", "handle",
				"operation", "handle_trigger",
				"bk_tenant_id", req.BKTenantID,
				"alert_id", req.AlertID,
				"action_id", req.ActionID,
				"error", err,
			)
			_ = c.client.XAck(context.WithoutCancel(ctx), c.cfg.Stream, c.cfg.Group, msg.ID).Err()
			return
		}
		// 临时错误（如锁冲突、存储短暂抖动）不 ACK，留待 PEL 恢复重试。
		c.logger.Warn("transient error handling trigger; leaving in PEL",
			"module", "handle",
			"operation", "handle_trigger",
			"bk_tenant_id", req.BKTenantID,
			"alert_id", req.AlertID,
			"action_id", req.ActionID,
			"error", err,
		)
		return
	}

	if ackErr := c.client.XAck(context.WithoutCancel(ctx), c.cfg.Stream, c.cfg.Group, msg.ID).Err(); ackErr != nil {
		c.logger.Warn("ack handle trigger failed",
			"module", "handle",
			"operation", "stream_ack",
			"message_id", msg.ID,
			"bk_tenant_id", req.BKTenantID,
			"alert_id", req.AlertID,
			"error", ackErr,
		)
	}
}

func decodeStreamTrigger(msg redis.XMessage) (TriggerRequest, error) {
	if rawBody, ok := msg.Values["body"]; ok {
		var text string
		switch v := rawBody.(type) {
		case string:
			text = v
		case []byte:
			text = string(v)
		default:
			return TriggerRequest{}, fmt.Errorf("%w: unsupported body field type", ErrInvalidInput)
		}
		var req TriggerRequest
		if err := json.Unmarshal([]byte(text), &req); err != nil {
			return TriggerRequest{}, fmt.Errorf("%w: invalid trigger json: %w", ErrInvalidInput, err)
		}
		return req, nil
	}

	// 兼容平铺 Redis Hash 字段格式。
	req := TriggerRequest{
		BKTenantID:   stringField(msg.Values, "bk_tenant_id"),
		AlertID:      firstNonEmpty(stringField(msg.Values, "linkd_alert_id"), stringField(msg.Values, "alert_id")),
		ActionID:     stringField(msg.Values, "action_id"),
		TriggerCause: TriggerCause(stringField(msg.Values, "trigger_cause")),
	}
	if ts := stringField(msg.Values, "evaluated_at"); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			req.EvaluatedAt = parsed
		}
	}
	if req.BKTenantID == "" || req.AlertID == "" || req.ActionID == "" {
		return TriggerRequest{}, fmt.Errorf("%w: missing required trigger fields", ErrInvalidInput)
	}
	return req, nil
}

func stringField(values map[string]any, key string) string {
	val, ok := values[key]
	if !ok || val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}
