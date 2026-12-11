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
	"sync"

	"linkd/internal/domain"
	"linkd/internal/kafkaclient"
)

const redactedToken = "******"

// SourceRoute 描述单个告警源在接入层的租户隔离、启停状态、Kafka 路由及鉴权配置。
type SourceRoute struct {
	EventSourceID  string                     `json:"event_source_id" yaml:"event_source_id"`
	BKTenantID     string                     `json:"bk_tenant_id" yaml:"bk_tenant_id"`
	Enabled        bool                       `json:"enabled" yaml:"enabled"`
	Brokers        []string                   `json:"brokers,omitempty" yaml:"brokers,omitempty"`
	Topic          string                     `json:"topic" yaml:"topic"`
	Security       kafkaclient.SecurityConfig `json:"security,omitempty" yaml:"security,omitempty"`
	Token          string                     `json:"token,omitempty" yaml:"token,omitempty"`
	AllowAnonymous bool                       `json:"allow_anonymous,omitempty" yaml:"allow_anonymous,omitempty"`
}

// Clone 返回不共享 Brokers 切片及安全配置指针的深拷贝。
func (r SourceRoute) Clone() SourceRoute {
	cloned := r
	if len(r.Brokers) > 0 {
		cloned.Brokers = append([]string(nil), r.Brokers...)
	}
	cloned.Security = r.Security.Clone()
	return cloned
}

// Redacted 返回隐藏鉴权令牌与 Kafka 敏感凭据的副本，供诊断展示使用。
func (r SourceRoute) Redacted() SourceRoute {
	redacted := r.Clone()
	if redacted.Token != "" {
		redacted.Token = redactedToken
	}
	redacted.Security = redacted.Security.Redacted()
	return redacted
}

// Validate 校验来源路由的身份标识、Kafka 目标与安全配置。
func (r SourceRoute) Validate() error {
	if err := domain.ValidateIdentityPart("event_source_id", r.EventSourceID, 32); err != nil {
		return err
	}
	if r.BKTenantID != "" {
		if err := domain.ValidateIdentityPart("bk_tenant_id", r.BKTenantID, 64); err != nil {
			return err
		}
	}
	if err := kafkaclient.ValidateTopic(r.Topic); err != nil {
		return fmt.Errorf("source %q topic: %w", r.EventSourceID, err)
	}
	if len(r.Brokers) > 0 {
		if _, err := kafkaclient.NormalizeBrokers(r.Brokers); err != nil {
			return fmt.Errorf("source %q brokers: %w", r.EventSourceID, err)
		}
	}
	if err := r.Security.Validate(); err != nil {
		return fmt.Errorf("source %q security: %w", r.EventSourceID, err)
	}
	return nil
}

// SourceResolver 按 event_source_id 解析告警源路由与鉴权配置。
// Wave 2 可直接基于 eventsource.Service 实现该窄接口。
type SourceResolver interface {
	Resolve(ctx context.Context, eventSourceID string) (SourceRoute, error)
}

// MemorySourceResolver 是并发安全的静态/内存来源路由解析器，用于测试与静态装配。
type MemorySourceResolver struct {
	mu     sync.RWMutex
	routes map[string]SourceRoute
}

// NewMemorySourceResolver 使用初始路由集合构造 MemorySourceResolver。
func NewMemorySourceResolver(routes ...SourceRoute) (*MemorySourceResolver, error) {
	resolver := &MemorySourceResolver{
		routes: make(map[string]SourceRoute, len(routes)),
	}
	for _, route := range routes {
		if err := resolver.Upsert(route); err != nil {
			return nil, err
		}
	}
	return resolver, nil
}

// Upsert 校验并登记或更新一个来源路由配置。
func (r *MemorySourceResolver) Upsert(route SourceRoute) error {
	if err := route.Validate(); err != nil {
		return err
	}
	cloned := route.Clone()
	if len(cloned.Brokers) > 0 {
		normalized, err := kafkaclient.NormalizeBrokers(cloned.Brokers)
		if err != nil {
			return err
		}
		cloned.Brokers = normalized
	}
	cloned.Security = cloned.Security.WithDefaults()

	r.mu.Lock()
	r.routes[cloned.EventSourceID] = cloned
	r.mu.Unlock()
	return nil
}

// Delete 删除指定 event_source_id 的路由配置。
func (r *MemorySourceResolver) Delete(eventSourceID string) {
	r.mu.Lock()
	delete(r.routes, eventSourceID)
	r.mu.Unlock()
}

// Resolve 按 event_source_id 查询路由；未命中时返回 ErrSourceNotFound。
func (r *MemorySourceResolver) Resolve(ctx context.Context, eventSourceID string) (SourceRoute, error) {
	if err := ctx.Err(); err != nil {
		return SourceRoute{}, err
	}
	r.mu.RLock()
	route, ok := r.routes[eventSourceID]
	r.mu.RUnlock()
	if !ok {
		return SourceRoute{}, ErrSourceNotFound
	}
	return route.Clone(), nil
}

var _ SourceResolver = (*MemorySourceResolver)(nil)
