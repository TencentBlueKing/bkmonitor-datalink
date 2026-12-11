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
	"fmt"
	"sync"
	"time"
)

var _ WindowState = (*MemoryWindowState)(nil)

type debounceSubjectKey struct {
	tenantID    string
	sourceID    string
	fingerprint string
}

type debounceWindowKey struct {
	subject       debounceSubjectKey
	policyID      string
	policyVersion int64
	ruleID        string
}

type aggKey struct {
	tenantID      string
	policyID      string
	policyVersion int64
	ruleID        string
	groupKey      string
}

type aggLeader struct {
	primaryAlertID string
	electedAt      time.Time
}

// MemoryWindowState 是并发安全的内存版滑窗与聚合选主实现，与 Redis Lua 保持完全一致的边界语义，供单测使用。
type MemoryWindowState struct {
	mu       sync.Mutex
	debounce map[debounceWindowKey]map[string]int64 // eventID -> timestamp_ms
	agg      map[aggKey]aggLeader
}

// NewMemoryWindowState 构造空内存滑窗状态管理器。
func NewMemoryWindowState() *MemoryWindowState {
	return &MemoryWindowState{
		debounce: make(map[debounceWindowKey]map[string]int64),
		agg:      make(map[aggKey]aggLeader),
	}
}

// RecordDebounce 在闭区间 [At-Window, At] 内按 EventID 去重计数并判断是否达到阈值。
func (m *MemoryWindowState) RecordDebounce(ctx context.Context, req DebounceRequest) (DebounceResult, error) {
	if err := ctx.Err(); err != nil {
		return DebounceResult{}, err
	}
	if err := req.Validate(); err != nil {
		return DebounceResult{}, err
	}
	wk := debounceWindowKey{
		subject: debounceSubjectKey{
			tenantID:    req.TenantID,
			sourceID:    req.SourceID,
			fingerprint: req.Fingerprint,
		},
		policyID:      req.PolicyID,
		policyVersion: req.PolicyVersion,
		ruleID:        req.RuleID,
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	members, ok := m.debounce[wk]
	if !ok {
		members = make(map[string]int64)
		m.debounce[wk] = members
	}

	atMS := req.At.UTC().UnixMilli()
	if existingMS, exists := members[req.EventID]; exists {
		atMS = existingMS
	}
	minMS := atMS - req.Window.Milliseconds()
	for id, ts := range members {
		if ts < minMS {
			delete(members, id)
		}
	}
	if _, exists := members[req.EventID]; !exists {
		if len(members) >= MaxDebounceWindowMembers {
			return DebounceResult{}, ErrWindowBudget
		}
		members[req.EventID] = atMS
	}

	count := 0
	for _, ts := range members {
		if ts >= minMS && ts <= atMS {
			count++
		}
	}
	return DebounceResult{
		Count:     count,
		Threshold: req.Threshold,
		Allowed:   count >= req.Threshold,
	}, nil
}

// ClearDebounce 清除指定 (tenant, source, fingerprint) 的全部防抖滑窗统计。
func (m *MemoryWindowState) ClearDebounce(ctx context.Context, tenantID, sourceID, fingerprint string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tenantID == "" || sourceID == "" || fingerprint == "" {
		return fmt.Errorf("%w: tenant, source and fingerprint are required", ErrInvalidInput)
	}
	target := debounceSubjectKey{tenantID: tenantID, sourceID: sourceID, fingerprint: fingerprint}

	m.mu.Lock()
	defer m.mu.Unlock()
	for wk := range m.debounce {
		if wk.subject == target {
			delete(m.debounce, wk)
		}
	}
	return nil
}

// ElectAggregatePrimary 在时间窗内为聚合分组原子选出首个有效主告警。
func (m *MemoryWindowState) ElectAggregatePrimary(ctx context.Context, req AggregateElectRequest) (AggregateElectResult, error) {
	if err := ctx.Err(); err != nil {
		return AggregateElectResult{}, err
	}
	if err := req.Validate(); err != nil {
		return AggregateElectResult{}, err
	}
	key := aggKey{
		tenantID:      req.TenantID,
		policyID:      req.PolicyID,
		policyVersion: req.PolicyVersion,
		ruleID:        req.RuleID,
		groupKey:      req.GroupKey,
	}
	at := req.At.UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.agg[key]; ok {
		// 仅当当前时刻严格超出旧主窗口上限（at > electedAt + window）才视为旧主过期并重新选主；
		// 并发微秒级乱序到达（at <= electedAt + window）必须复用已选出的唯一主告警，防止重复选主。
		if !at.After(existing.electedAt.Add(req.Window)) {
			if existing.primaryAlertID == req.AlertID {
				return AggregateElectResult{IsPrimary: true, PrimaryAlertID: req.AlertID}, nil
			}
			return AggregateElectResult{IsPrimary: false, PrimaryAlertID: existing.primaryAlertID}, nil
		}
	}
	m.agg[key] = aggLeader{
		primaryAlertID: req.AlertID,
		electedAt:      at,
	}
	return AggregateElectResult{IsPrimary: true, PrimaryAlertID: req.AlertID}, nil
}

// InvalidateAggregatePrimary 仅当当前主告警仍等于 expectedPrimaryID 时原子移除选主记录，
// 防止旧主终结后残留死引用，同时避免误删新选出的主告警。
func (m *MemoryWindowState) InvalidateAggregatePrimary(ctx context.Context, req AggregateElectRequest, expectedPrimaryID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expectedPrimaryID == "" {
		return nil
	}
	key := aggKey{
		tenantID:      req.TenantID,
		policyID:      req.PolicyID,
		policyVersion: req.PolicyVersion,
		ruleID:        req.RuleID,
		groupKey:      req.GroupKey,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.agg[key]; ok && existing.primaryAlertID == expectedPrimaryID {
		delete(m.agg, key)
	}
	return nil
}
