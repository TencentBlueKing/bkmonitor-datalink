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
	"context"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/twmb/franz-go/pkg/kgo"
	"linkd/internal/kafkaclient"
)

const (
	defaultKafkaClientID      = "linkd-ingest"
	defaultKafkaRecordRetries = 2 // 首次发送 + 最多 2 次重试 = 总计 3 次尝试
	defaultKafkaBufferedRecs  = 4096
	defaultKafkaBufferedBytes = 16 << 20
)

// Publisher 将编码后的标准告警事件发布到消息队列。
// topic 与 key 由接入服务按来源路由和确定性分区规则计算，保证同指纹事件分区有序。
type Publisher interface {
	Publish(ctx context.Context, topic, key string, payload []byte) error
}

// HeaderPublisher 是可选扩展接口；实现方可在发布时同时写入 Kafka Record Headers
// （如 bk_tenant_id、event_source_id），便于下游 Kafka 消费适配器直接读取元数据。
type HeaderPublisher interface {
	Publisher
	PublishWithHeaders(ctx context.Context, topic, key string, payload []byte, headers map[string]string) error
}

// KafkaPublisherConfig 描述 KafkaPublisher 的连接与预算参数。
type KafkaPublisherConfig struct {
	Brokers                []string
	ClientID               string
	MaxMessageBytes        int
	MaxBufferedRecs        int
	MaxBufferedBytes       int
	AllowAutoTopicCreation bool
	Security               kafkaclient.SecurityConfig
}

// WithDefaults 返回补齐安全默认预算且不共享 Brokers 切片的副本。
func (c KafkaPublisherConfig) WithDefaults() KafkaPublisherConfig {
	c.Brokers = append([]string(nil), c.Brokers...)
	if c.ClientID == "" {
		c.ClientID = defaultKafkaClientID
	}
	if c.MaxMessageBytes == 0 {
		c.MaxMessageBytes = DefaultMaxEventBytes
	}
	if c.MaxBufferedRecs == 0 {
		c.MaxBufferedRecs = defaultKafkaBufferedRecs
	}
	if c.MaxBufferedBytes == 0 {
		c.MaxBufferedBytes = defaultKafkaBufferedBytes
	}
	c.Security = c.Security.WithDefaults()
	return c
}

// Validate 校验 broker、client_id、消息预算和安全配置。
func (c KafkaPublisherConfig) Validate() error {
	c = c.WithDefaults()
	if _, err := kafkaclient.NormalizeBrokers(c.Brokers); err != nil {
		return err
	}
	if err := kafkaclient.ValidateClientID(c.ClientID); err != nil {
		return err
	}
	if c.MaxMessageBytes <= 0 || c.MaxMessageBytes > math.MaxInt32-1024 {
		return fmt.Errorf("kafka max_message_bytes must be between 1 and %d", math.MaxInt32-1024)
	}
	if c.MaxBufferedRecs <= 0 {
		return fmt.Errorf("kafka max_buffered_records must be positive")
	}
	if c.MaxBufferedBytes <= 0 {
		return fmt.Errorf("kafka max_buffered_bytes must be positive")
	}
	if err := c.Security.Validate(); err != nil {
		return err
	}
	_, err := c.Security.BuildTLSConfig()
	return err
}

type kafkaProducerClient interface {
	ProduceSync(ctx context.Context, records ...*kgo.Record) kgo.ProduceResults
	Flush(ctx context.Context) error
	Close()
}

// KafkaPublisher 基于 github.com/twmb/franz-go 实现同步 ACK 的可靠 Kafka 发布器。
// 使用 AllISRAcks 与 StickyKey 分区策略确保同 key 事件落入同一分区且有序确认，
// 并通过读写锁与 Flush 支持优雅关闭，防止关闭期间并发写入或丢失在途消息。
type KafkaPublisher struct {
	mu     sync.RWMutex
	closed bool
	client kafkaProducerClient
}

// NewKafkaPublisher 创建并初始化一个面向真实 Kafka 集群的 KafkaPublisher。
func NewKafkaPublisher(cfg KafkaPublisherConfig) (*KafkaPublisher, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("create kafka publisher: %w", err)
	}
	opts, err := kafkaclient.ClientOptions(cfg.Brokers, cfg.ClientID, cfg.Security)
	if err != nil {
		return nil, fmt.Errorf("create kafka publisher options: %w", err)
	}
	batchMaxBytes := min(cfg.MaxMessageBytes+1024, 1<<30)
	//nolint:gosec // G115: batchMaxBytes 已在上方限定到 [1, 1<<30]，不会溢出 int32。
	opts = append(opts,
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordRetries(defaultKafkaRecordRetries),
		kgo.MaxBufferedRecords(cfg.MaxBufferedRecs),
		kgo.MaxBufferedBytes(cfg.MaxBufferedBytes),
		kgo.ProducerBatchMaxBytes(int32(batchMaxBytes)),
	)
	if cfg.AllowAutoTopicCreation {
		opts = append(opts, kgo.AllowAutoTopicCreation())
	}
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	return newKafkaPublisherWithClient(client), nil
}

func newKafkaPublisherWithClient(client kafkaProducerClient) *KafkaPublisher {
	return &KafkaPublisher{client: client}
}

// Publish 将载荷以指定 key 同步发布到目标 topic 并等待 broker ACK。
func (p *KafkaPublisher) Publish(ctx context.Context, topic, key string, payload []byte) error {
	return p.PublishWithHeaders(ctx, topic, key, payload, nil)
}

// PublishWithHeaders 将载荷连同确定性排序的 Kafka headers 同步发布到目标 topic。
func (p *KafkaPublisher) PublishWithHeaders(
	ctx context.Context,
	topic, key string,
	payload []byte,
	headers map[string]string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := kafkaclient.ValidateTopic(topic); err != nil {
		return fmt.Errorf("publish kafka message: %w", err)
	}

	// 持读锁保护在途 ProduceSync，Close() 需获取写锁等待所有在途发送结束后再关闭底层 client。
	p.mu.RLock()
	if p.closed || p.client == nil {
		p.mu.RUnlock()
		return ErrPublisherClosed
	}
	client := p.client

	record := &kgo.Record{
		Topic: topic,
		Value: append([]byte(nil), payload...),
	}
	if key != "" {
		record.Key = []byte(key)
	}
	if len(headers) > 0 {
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		record.Headers = make([]kgo.RecordHeader, 0, len(keys))
		for _, k := range keys {
			record.Headers = append(record.Headers, kgo.RecordHeader{
				Key:   k,
				Value: []byte(headers[k]),
			})
		}
	}

	err := client.ProduceSync(ctx, record).FirstErr()
	p.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("produce kafka record to topic %q: %w", topic, err)
	}
	return nil
}

// Close 拒绝新发布、刷新在途缓冲记录并释放底层 Kafka 连接；重复调用是幂等的。
func (p *KafkaPublisher) Close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	client := p.client
	p.mu.Unlock()

	if client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	flushErr := client.Flush(ctx)
	client.Close()
	if flushErr != nil {
		return fmt.Errorf("flush kafka publisher on close: %w", flushErr)
	}
	return nil
}

// PublishedMessage 记录 MemoryPublisher 接收到的单条消息快照。
type PublishedMessage struct {
	Topic   string
	Key     string
	Payload []byte
	Headers map[string]string
}

// MemoryPublisher 是并发安全的内存发布器实现，供单元测试与本地离线验证使用。
type MemoryPublisher struct {
	mu       sync.Mutex
	closed   bool
	messages []PublishedMessage
	onPub    func(ctx context.Context, topic, key string, payload []byte) error
}

// NewMemoryPublisher 创建一个新的内存发布器。
func NewMemoryPublisher() *MemoryPublisher {
	return &MemoryPublisher{}
}

// SetHook 注入自定义发布回调（如模拟第 N 条发布失败），仅用于测试。
func (m *MemoryPublisher) SetHook(fn func(ctx context.Context, topic, key string, payload []byte) error) {
	m.mu.Lock()
	m.onPub = fn
	m.mu.Unlock()
}

// Publish 实现 Publisher 接口。
func (m *MemoryPublisher) Publish(ctx context.Context, topic, key string, payload []byte) error {
	return m.PublishWithHeaders(ctx, topic, key, payload, nil)
}

// PublishWithHeaders 实现 HeaderPublisher 接口。
func (m *MemoryPublisher) PublishWithHeaders(
	ctx context.Context,
	topic, key string,
	payload []byte,
	headers map[string]string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrPublisherClosed
	}
	hook := m.onPub
	m.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, topic, key, payload); err != nil {
			return err
		}
	}

	copiedHeaders := make(map[string]string, len(headers))
	for k, v := range headers {
		copiedHeaders[k] = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrPublisherClosed
	}
	m.messages = append(m.messages, PublishedMessage{
		Topic:   topic,
		Key:     key,
		Payload: append([]byte(nil), payload...),
		Headers: copiedHeaders,
	})
	return nil
}

// Messages 返回所有已成功发布消息的深拷贝快照。
func (m *MemoryPublisher) Messages() []PublishedMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PublishedMessage, len(m.messages))
	for i, msg := range m.messages {
		hdrs := make(map[string]string, len(msg.Headers))
		for k, v := range msg.Headers {
			hdrs[k] = v
		}
		out[i] = PublishedMessage{
			Topic:   msg.Topic,
			Key:     msg.Key,
			Payload: append([]byte(nil), msg.Payload...),
			Headers: hdrs,
		}
	}
	return out
}

// Close 关闭内存发布器，使后续 Publish 返回 ErrPublisherClosed。
func (m *MemoryPublisher) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
}

var (
	_ Publisher       = (*KafkaPublisher)(nil)
	_ HeaderPublisher = (*KafkaPublisher)(nil)
	_ Publisher       = (*MemoryPublisher)(nil)
	_ HeaderPublisher = (*MemoryPublisher)(nil)
)
