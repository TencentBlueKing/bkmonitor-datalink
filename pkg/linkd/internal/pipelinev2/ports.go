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
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/policyv2"
	"linkd/internal/store"
)

const (
	// DefaultTriggerStream 是 Linkd 2.0 Handle 触发消息默认写入的 Redis Stream 名称。
	DefaultTriggerStream = "linkd:handle:triggers"
	// MaxDebounceWindowMembers 是单个防抖滑窗允许记录的最大不同 EventID 数量。
	MaxDebounceWindowMembers = 10000
	defaultMaxCASRetries     = 3
)

var (
	// ErrInvalidInput 表示传入的 Event、请求或依赖参数不合法。
	ErrInvalidInput = errors.New("pipelinev2: invalid input")
	// ErrWindowBudget 表示防抖滑窗成员数超过硬预算上限（10000）。
	ErrWindowBudget = errors.New("pipelinev2: debounce window member budget exceeded")
	// ErrWindowState 表示滑窗或选主状态格式异常。
	ErrWindowState = errors.New("pipelinev2: invalid window state")
)

// Store 组合 Linkd 基础逻辑对象存储与 2.0 面向检索及字段所有权的扩展仓储能力。
// memory.Repository 与 elasticsearch.Repository 均直接实现本接口。
type Store interface {
	store.Repository
	store.V2Store
}

// PolicyCatalog 读取指定租户与策略类型的最新生效已发布 Release 目录。
// *policyv2.Service 直接实现本接口。
type PolicyCatalog interface {
	ListActiveReleases(ctx context.Context, tenantID string, kinds ...policyv2.Kind) (policyv2.CatalogSnapshot, error)
}

// DebounceRequest 描述一次防抖滑窗计数请求，窗口为闭区间 [At-Window, At] 且按 EventID 去重。
type DebounceRequest struct {
	TenantID      string
	SourceID      string
	Fingerprint   string
	PolicyID      string
	PolicyVersion int64
	RuleID        string
	EventID       string
	At            time.Time
	Window        time.Duration
	Threshold     int
}

// Validate 校验防抖请求参数与预算边界。
func (r DebounceRequest) Validate() error {
	if err := domain.ValidateIdentityPart("bk_tenant_id", r.TenantID, 64); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if err := domain.ValidateIdentityPart("event_source_id", r.SourceID, 32); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if r.Fingerprint == "" || len(r.Fingerprint) > 128 {
		return fmt.Errorf("%w: invalid fingerprint", ErrInvalidInput)
	}
	if r.PolicyID == "" || r.PolicyVersion < 1 || r.RuleID == "" {
		return fmt.Errorf("%w: invalid policy rule identity", ErrInvalidInput)
	}
	if r.EventID == "" || len(r.EventID) > domain.EntityIDMaxBytes {
		return fmt.Errorf("%w: invalid event_id", ErrInvalidInput)
	}
	if r.At.IsZero() || r.Window < time.Second || r.Window > 30*24*time.Hour {
		return fmt.Errorf("%w: invalid debounce timestamp or window", ErrInvalidInput)
	}
	if r.Threshold < 1 || r.Threshold > MaxDebounceWindowMembers {
		return fmt.Errorf("%w: invalid debounce threshold %d", ErrInvalidInput, r.Threshold)
	}
	return nil
}

// DebounceResult 返回单次防抖滑窗计数后的去重计数与是否达到放行阈值。
type DebounceResult struct {
	Count     int
	Threshold int
	Allowed   bool
}

// AggregateElectRequest 描述 aggregate 收敛方案在同一分组键上的原子选主请求。
type AggregateElectRequest struct {
	TenantID      string
	PolicyID      string
	PolicyVersion int64
	RuleID        string
	GroupKey      string
	AlertID       string
	At            time.Time
	Window        time.Duration
}

// Validate 校验聚合选主请求的必要字段。
func (r AggregateElectRequest) Validate() error {
	if err := domain.ValidateIdentityPart("bk_tenant_id", r.TenantID, 64); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if r.PolicyID == "" || r.PolicyVersion < 1 || r.RuleID == "" || r.GroupKey == "" {
		return fmt.Errorf("%w: invalid aggregate election identity", ErrInvalidInput)
	}
	if r.AlertID == "" || len(r.AlertID) > domain.EntityIDMaxBytes {
		return fmt.Errorf("%w: invalid alert_id", ErrInvalidInput)
	}
	if r.At.IsZero() || r.Window <= 0 {
		return fmt.Errorf("%w: invalid aggregate timestamp or window", ErrInvalidInput)
	}
	return nil
}

// AggregateElectResult 返回聚合分组原子选主的结果。
type AggregateElectResult struct {
	IsPrimary      bool
	PrimaryAlertID string
}

// WindowState 抽象防抖滑窗与聚合原子选主的协调状态后端，提供内存与 Redis Lua 双实现。
type WindowState interface {
	RecordDebounce(ctx context.Context, req DebounceRequest) (DebounceResult, error)
	ClearDebounce(ctx context.Context, tenantID, sourceID, fingerprint string) error
	ElectAggregatePrimary(ctx context.Context, req AggregateElectRequest) (AggregateElectResult, error)
	InvalidateAggregatePrimary(ctx context.Context, req AggregateElectRequest, expectedPrimaryID string) error
}

// TriggerEmitter 抽象 Handle 触发消息发射端口，提供内存与 Redis Stream 双实现。
type TriggerEmitter interface {
	EmitTrigger(ctx context.Context, req handle.TriggerRequest) error
}

// Dependencies 聚合 Linkd 2.0 流水线引擎的全部可注入接口依赖。
type Dependencies struct {
	Store            Store
	Catalog          PolicyCatalog
	Windows          WindowState
	Emitter          TriggerEmitter
	CMDB             policyv2.CMDBLookup
	CMDBRelations    policyv2.CMDBRelationProvider
	Targets          policyv2.TargetResolver
	Calendars        policyv2.CalendarProvider
	SeverityPriority map[string]int
	Clock            func() time.Time
	Logger           *slog.Logger
}

// ProcessResult 总结单条 Event 经过 Linkd 2.0 五阶段流水线后的最终状态与副作用。
type ProcessResult struct {
	Event             store.StoredEvent
	Alert             *store.StoredAlert
	EventState        domain.EventProcessState
	Outcome           string
	ReasonCode        string
	AlreadyProcessed  bool
	AlertCreated      bool
	AlertUpdated      bool
	AlertClosed       bool
	SeverityUpgraded  bool
	Suppressed        bool
	Shielded          bool
	Converged         bool
	PrimaryAlertID    string
	TriggerEmitted    bool
	Trigger           *handle.TriggerRequest
	EnrichPolicyID    string
	EnrichPolicyVer   int64
	SuppressionPolicy string
	ShieldPolicyID    string
	ConvergencePolicy string
}

// RecheckShieldsResult 总结一次 RecheckShields 扫描的执行统计。
type RecheckShieldsResult struct {
	Scanned    int
	Reopened   int
	KeptMasked int
	Converged  int
	Triggered  int
	AlertIDs   []string
}

// defaultSeverityPriority 定义常见告警级别的默认优先级（数值越小越严重）。
func defaultSeverityPriority() map[string]int {
	return map[string]int{
		"critical": 1,
		"fatal":    1,
		"p0":       1,
		"1":        1,
		"error":    2,
		"high":     2,
		"p1":       2,
		"2":        2,
		"warning":  3,
		"warn":     3,
		"medium":   3,
		"p2":       3,
		"3":        3,
		"info":     4,
		"remind":   4,
		"low":      4,
		"p3":       4,
		"4":        4,
	}
}

// compiledPolicyCache 按不可变发布版本与请求摘要缓存编译后的策略对象，避免热路径重复编译正则与 AST。
type compiledPolicyCache struct {
	mu    sync.RWMutex
	items map[string]*policyv2.CompiledPolicy
}

func newCompiledPolicyCache() *compiledPolicyCache {
	return &compiledPolicyCache{items: make(map[string]*policyv2.CompiledPolicy)}
}

func (c *compiledPolicyCache) getOrCompile(rel policyv2.Release) (*policyv2.CompiledPolicy, error) {
	if rel.Spec == nil {
		return nil, fmt.Errorf("%w: release %s/%s@%d missing spec", ErrInvalidInput, rel.Kind, rel.ID, rel.Version)
	}
	key := fmt.Sprintf("%s|%s|%s|%d|%s", rel.TenantID, rel.Kind, rel.ID, rel.Version, rel.RequestDigest)
	c.mu.RLock()
	if hit, ok := c.items[key]; ok {
		c.mu.RUnlock()
		return hit, nil
	}
	c.mu.RUnlock()

	compiled, err := policyv2.Compile(rel.Spec.Policy, policyv2.CompileOptions{
		FieldBindings:         rel.Spec.FieldBindings,
		BindingsDigest:        rel.Spec.BindingsDigest,
		RequireFieldBindings:  len(rel.Spec.FieldBindings) > 0,
		RequireBindingsDigest: len(rel.Spec.FieldBindings) > 0,
	})
	if err != nil {
		return nil, fmt.Errorf("compile policy %s/%s@%d: %w", rel.Kind, rel.ID, rel.Version, err)
	}

	c.mu.Lock()
	c.items[key] = compiled
	c.mu.Unlock()
	return compiled, nil
}
