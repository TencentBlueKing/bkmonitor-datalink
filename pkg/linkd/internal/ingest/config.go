// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultMaxRequestBytes 是单个 HTTP 上报请求的默认字节上限（4 MiB）。
	DefaultMaxRequestBytes int64 = 4 << 20
	// DefaultMaxEventBytes 是单条编码后 Kafka 标准事件载荷的默认字节上限（1 MiB）。
	DefaultMaxEventBytes = 1 << 20
	// DefaultMaxBatchSize 是单次批量上报允许的默认最大事件条数。
	DefaultMaxBatchSize = 256
	// DefaultPublishTimeout 是单次向 Kafka 发布批次的默认超时上限。
	DefaultPublishTimeout = 15 * time.Second
)

var (
	// ErrSourceNotFound 表示请求的 event_source_id 未注册。
	ErrSourceNotFound = errors.New("event source not found")
	// ErrSourceDisabled 表示目标告警源已被禁用。
	ErrSourceDisabled = errors.New("event source is disabled")
	// ErrUnauthorized 表示来源鉴权失败或缺少有效令牌。
	ErrUnauthorized = errors.New("unauthorized event source request")
	// ErrPublisherClosed 表示发布器已关闭，不再接受新消息。
	ErrPublisherClosed = errors.New("ingest publisher is closed")
)

// Config 描述统一标准告警接入端的预算与扩展字段处理策略。
type Config struct {
	// MaxRequestBytes 限制单个 HTTP 请求体字节数，默认 4 MiB。
	MaxRequestBytes int64
	// MaxEventBytes 限制单条序列化后投递到 Kafka 的事件字节数，默认 1 MiB。
	MaxEventBytes int
	// MaxBatchSize 限制单次请求允许的最大事件条数，默认 256。
	MaxBatchSize int
	// PublishTimeout 限制单次批次发布等待底层 broker 确认的超时时间，默认 15s。
	PublishTimeout time.Duration
	// CollectTopLevelExtraFields 为 true 时，将事件顶层非保留自定义字段收纳至 extra_data；
	// 为 false（默认）时，拒绝未知顶层字段，仅接受显式 extra_data JSON 对象。
	CollectTopLevelExtraFields bool
}

// WithDefaults 返回补齐合理预算默认值的副本。
func (c Config) WithDefaults() Config {
	if c.MaxRequestBytes == 0 {
		c.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if c.MaxEventBytes == 0 {
		c.MaxEventBytes = DefaultMaxEventBytes
	}
	if c.MaxBatchSize == 0 {
		c.MaxBatchSize = DefaultMaxBatchSize
	}
	if c.PublishTimeout == 0 {
		c.PublishTimeout = DefaultPublishTimeout
	}
	return c
}

// Validate 校验接入端预算配置。
func (c Config) Validate() error {
	c = c.WithDefaults()
	if c.MaxRequestBytes <= 0 {
		return fmt.Errorf("ingest max_request_bytes must be positive: %d", c.MaxRequestBytes)
	}
	if c.MaxEventBytes <= 0 {
		return fmt.Errorf("ingest max_event_bytes must be positive: %d", c.MaxEventBytes)
	}
	if int64(c.MaxEventBytes) > c.MaxRequestBytes {
		return fmt.Errorf("ingest max_event_bytes (%d) must not exceed max_request_bytes (%d)", c.MaxEventBytes, c.MaxRequestBytes)
	}
	if c.MaxBatchSize <= 0 {
		return fmt.Errorf("ingest max_batch_size must be positive: %d", c.MaxBatchSize)
	}
	if c.PublishTimeout <= 0 {
		return fmt.Errorf("ingest publish_timeout must be positive: %s", c.PublishTimeout)
	}
	return nil
}
