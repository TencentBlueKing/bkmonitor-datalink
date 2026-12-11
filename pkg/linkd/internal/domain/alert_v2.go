// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package domain

import (
	"fmt"
	"slices"
	"time"
)

// AlertConvergence 记录 Linkd 2.0 告警在收敛域的主子关系、策略归属与展示计数。
type AlertConvergence struct {
	State          string     `json:"state,omitempty"`
	Role           string     `json:"role,omitempty"`
	PrimaryAlertID string     `json:"primary_alert_id,omitempty"`
	PolicyID       string     `json:"policy_id,omitempty"`
	Scheme         string     `json:"scheme,omitempty"`
	ChildCount     int        `json:"child_count,omitempty"`
	Detail         JSONObject `json:"detail,omitempty"`
}

// Clone 深拷贝告警收敛信息。
func (c *AlertConvergence) Clone() *AlertConvergence {
	if c == nil {
		return nil
	}
	copied := *c
	copied.Detail = c.Detail.Clone()
	return &copied
}

// Normalize 规范化动态 JSON 载荷并执行校验。
func (c *AlertConvergence) Normalize() (*AlertConvergence, error) {
	if c == nil {
		return nil, nil
	}
	copied := c.Clone()
	if copied.Detail != nil {
		var err error
		copied.Detail, err = copied.Detail.Normalize()
		if err != nil {
			return nil, fmt.Errorf("alert convergence detail: %w", err)
		}
	}
	if err := copied.Validate(); err != nil {
		return nil, err
	}
	return copied, nil
}

// Validate 校验告警收敛字段边界。
func (c *AlertConvergence) Validate() error {
	if c == nil {
		return nil
	}
	if c.ChildCount < 0 {
		return fmt.Errorf("alert convergence child_count must not be negative")
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"convergence.state", c.State, 64},
		{"convergence.role", c.Role, 64},
		{"convergence.primary_alert_id", c.PrimaryAlertID, EntityIDMaxBytes},
		{"convergence.policy_id", c.PolicyID, 128},
		{"convergence.scheme", c.Scheme, 64},
	} {
		if err := validateOptionalTextLength(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	return nil
}

// AlertDisposal 记录 Linkd 2.0 告警处置编排状态；仅由 linkd handle 进程按字段所有权写回，
// 不与 Lifecycle 字段互相覆盖。
type AlertDisposal struct {
	Status       AlertDisposalStatus `json:"status,omitempty"`
	Action       string              `json:"action,omitempty"`
	PolicyID     string              `json:"policy_id,omitempty"`
	Assignees    []string            `json:"assignees,omitempty"`
	Responder    string              `json:"responder,omitempty"`
	TicketID     string              `json:"ticket_id,omitempty"`
	HealTaskID   string              `json:"heal_task_id,omitempty"`
	NotifyStatus string              `json:"notify_status,omitempty"`
	UpdatedAt    time.Time           `json:"updated_at,omitzero"`
	Summary      JSONObject          `json:"summary,omitempty"`
}

// Clone 深拷贝处置展示快照。
func (d *AlertDisposal) Clone() *AlertDisposal {
	if d == nil {
		return nil
	}
	copied := *d
	copied.Assignees = slices.Clone(d.Assignees)
	if !copied.UpdatedAt.IsZero() {
		copied.UpdatedAt = normalizeTime(copied.UpdatedAt)
	}
	copied.Summary = d.Summary.Clone()
	return &copied
}

// Normalize 规范化处置状态中的负责人集合、UTC 时间与 Summary JSON，并执行字段校验。
func (d *AlertDisposal) Normalize() (*AlertDisposal, error) {
	if d == nil {
		return nil, nil
	}
	copied := d.Clone()
	if len(copied.Assignees) > 0 {
		slices.Sort(copied.Assignees)
		copied.Assignees = slices.Compact(copied.Assignees)
	} else {
		copied.Assignees = nil
	}
	if copied.Summary != nil {
		var err error
		copied.Summary, err = copied.Summary.Normalize()
		if err != nil {
			return nil, fmt.Errorf("alert disposal summary: %w", err)
		}
	}
	if err := copied.Validate(); err != nil {
		return nil, err
	}
	return copied, nil
}

// Validate 校验告警处置字段枚举与长度预算。
func (d *AlertDisposal) Validate() error {
	if d == nil {
		return nil
	}
	if d.Status != "" && !d.Status.Valid() {
		return fmt.Errorf("alert disposal status is invalid: %q", d.Status)
	}
	if len(d.Assignees) > 256 {
		return fmt.Errorf("alert disposal assignees exceed budget")
	}
	for _, assignee := range d.Assignees {
		if err := validateTextLength("disposal.assignee", assignee, 1, 256); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"disposal.action", d.Action, 64},
		{"disposal.policy_id", d.PolicyID, 128},
		{"disposal.responder", d.Responder, 256},
		{"disposal.ticket_id", d.TicketID, 256},
		{"disposal.heal_task_id", d.HealTaskID, 256},
		{"disposal.notify_status", d.NotifyStatus, 64},
	} {
		if err := validateOptionalTextLength(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	return nil
}
