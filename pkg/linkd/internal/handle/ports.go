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
	"slices"
	"strings"
	"time"
)

// AlertViewReader 读取告警只读快照，不负责写回任何字段。
type AlertViewReader interface {
	GetAlertView(ctx context.Context, tenantID, alertID string) (AlertView, error)
}

// AlertDisposalUpdater 仅更新 Alert.disposal 字段，禁止覆写 Lifecycle 核心事实字段。
type AlertDisposalUpdater interface {
	UpdateAlertDisposal(ctx context.Context, tenantID, alertID string, disposal AlertDisposal) error
}

// PolicyEvaluator 接收触发上下文与只读告警视图，返回所有命中的 AlertHandlePolicy 规则。
type PolicyEvaluator interface {
	Evaluate(ctx context.Context, req TriggerRequest, alert AlertView) ([]MatchedHandleRule, error)
}

// AssigneeResolver 将值班组、用户、用户组和部门选择器实时解析为当前处理人列表。
type AssigneeResolver interface {
	ResolveAssignees(ctx context.Context, tenantID, alertID string, selector AssigneeSelector, at time.Time) ([]string, error)
}

// CloseAlertClient 向 Lifecycle 提交单向关闭告警指令。
type CloseAlertClient interface {
	CloseAlert(ctx context.Context, cmd CloseAlertCommand) error
}

// ActionExecutor 抽象外部原子动作执行器（工单建查单、自愈启查态、辅助分析）。
type ActionExecutor interface {
	Execute(ctx context.Context, req ActionExecuteRequest) (ActionExecuteResponse, error)
}

// Notifier 抽象通知外发渠道适配层。
type Notifier interface {
	Send(ctx context.Context, msg NotifyMessage) error
}

// Lease 表示单条告警在租户内的串行互斥租约。
type Lease struct {
	Key   string
	Token string
}

// LeaseManager 管理按 (bk_tenant_id, alert_id) 隔离的告警分布式租约。
type LeaseManager interface {
	Acquire(ctx context.Context, tenantID, alertID string, ttl time.Duration) (Lease, error)
	Renew(ctx context.Context, lease Lease, ttl time.Duration) error
	Release(ctx context.Context, lease Lease) error
}

// DirectAssigneeResolver 是默认分派人解析器：未注入外部组织/值班服务时，
// 按用户、值班组、用户组、部门顺序展开并去重；四类均为空时返回空切片以触发 unassigned 兜底。
type DirectAssigneeResolver struct{}

// ResolveAssignees 展开并去重静态选人标识。
func (DirectAssigneeResolver) ResolveAssignees(_ context.Context, _, _ string, selector AssigneeSelector, _ time.Time) ([]string, error) {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(selector.Users)+len(selector.DutyGroups)+len(selector.Groups)+len(selector.Departments))
	appendUnique := func(prefix string, items []string) {
		for _, item := range items {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			val := trimmed
			if prefix != "" {
				val = prefix + ":" + trimmed
			}
			if _, ok := seen[val]; ok {
				continue
			}
			seen[val] = struct{}{}
			out = append(out, val)
		}
	}
	appendUnique("", selector.Users)
	appendUnique("duty", selector.DutyGroups)
	appendUnique("group", selector.Groups)
	appendUnique("dept", selector.Departments)
	return out, nil
}

func mergeUniqueStrings(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func containsString(items []string, target string) bool {
	return slices.Contains(items, strings.TrimSpace(target))
}
