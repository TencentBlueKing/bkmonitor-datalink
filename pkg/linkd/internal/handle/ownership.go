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
	"errors"
	"fmt"
	"strings"
	"time"

	"linkd/internal/handle/storage"
)

// OwnershipMode 定义告警处置归属路由模式，支撑从 KAC 平滑切流到 Linkd Handle。
type OwnershipMode string

const (
	OwnershipModeLinkdOnly OwnershipMode = "linkd_only"
	OwnershipModeKACOnly   OwnershipMode = "kac_only"
	OwnershipModeDual      OwnershipMode = "dual"

	OwnerLinkd = "linkd"
	OwnerKAC   = "kac"
)

// ErrOwnershipPending 表示切流期间仍需确认执行归属。
var ErrOwnershipPending = errors.New("alert disposition owner is pending")

// OwnershipRouter 基于 handle_execute_owners 决定每条告警的唯一正式执行归属。
// 已登记归属的在途告警始终延续原执行方，确保切换或回滚期间零双发、零漏单。
type OwnershipRouter struct {
	store storage.Store
	mode  OwnershipMode
	now   func() time.Time
}

// NewOwnershipRouter 创建告警处置归属路由器；空 mode 默认 linkd_only。
func NewOwnershipRouter(store storage.Store, mode OwnershipMode, now func() time.Time) *OwnershipRouter {
	if mode == "" {
		mode = OwnershipModeLinkdOnly
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &OwnershipRouter{store: store, mode: mode, now: now}
}

// Owner 读取已经固定的执行归属。空值表示尚未登记。
func (r *OwnershipRouter) Owner(ctx context.Context, tenantID, alertID string) (string, error) {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(alertID) == "" {
		return "", fmt.Errorf("%w: bk_tenant_id and alert_id are required", ErrInvalidInput)
	}
	record, found, err := r.store.GetOwner(ctx, tenantID, alertID)
	if err != nil {
		return "", fmt.Errorf("query execute owner: %w", err)
	}
	if !found {
		return "", nil
	}
	if record.Ownership != OwnerKAC && record.Ownership != OwnerLinkd {
		return "", fmt.Errorf("invalid stored execute owner for alert %q", alertID)
	}
	return record.Ownership, nil
}

// BindOwner 固化经调用方确认的归属，并以存储中胜出的值为准。
func (r *OwnershipRouter) BindOwner(ctx context.Context, tenantID, alertID, proposed string) (string, error) {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(alertID) == "" || (proposed != OwnerKAC && proposed != OwnerLinkd) {
		return "", fmt.Errorf("%w: bk_tenant_id, alert_id and valid owner are required", ErrInvalidInput)
	}
	now := r.now()
	actual, _, err := r.store.SetOwnerIfAbsent(ctx, storage.ExecuteOwnerRecord{
		BKTenantID: tenantID,
		AlertID:    alertID,
		Ownership:  proposed,
		CreatedAt:  now,
		UpdatedAt:  now,
	})
	if err != nil {
		return "", fmt.Errorf("bind execute owner: %w", err)
	}
	if actual.Ownership != OwnerKAC && actual.Ownership != OwnerLinkd {
		return "", fmt.Errorf("invalid stored execute owner for alert %q", alertID)
	}
	return actual.Ownership, nil
}

// ShouldHandle 判定指定租户下的告警是否归属当前 Linkd Handle 进程执行。
func (r *OwnershipRouter) ShouldHandle(ctx context.Context, tenantID, alertID string) (bool, string, error) {
	owner, err := r.Owner(ctx, tenantID, alertID)
	if err != nil {
		return false, "", err
	}
	if owner != "" {
		return owner == OwnerLinkd, owner, nil
	}
	if r.mode == OwnershipModeDual {
		// 切流期间由掌握存量执行事实的调用方先登记归属，触发消息留待恢复。
		return false, "", ErrOwnershipPending
	}
	target := OwnerLinkd
	if r.mode == OwnershipModeKACOnly {
		target = OwnerKAC
	}
	owner, err = r.BindOwner(ctx, tenantID, alertID, target)
	return owner == OwnerLinkd, owner, err
}
