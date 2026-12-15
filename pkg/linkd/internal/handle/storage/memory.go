// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package storage

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"
)

// MemoryStore 提供并发安全、严格租户隔离的内存持久化实现，供单元测试与本地调试使用。
type MemoryStore struct {
	mu            sync.RWMutex
	nextID        uint64
	owners        map[string]ExecuteOwnerRecord
	decisions     map[string]ExecuteDecisionRecord
	steps         map[string]StepExecutionRecord
	reminders     map[uint64]ReminderRecord
	upgrades      map[uint64]UpgradeRecord
	notifications map[string]NotificationRecord
	receipts      map[string]OperationReceiptRecord
}

// NewMemoryStore 创建一个空的 MemoryStore。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		owners:        make(map[string]ExecuteOwnerRecord),
		decisions:     make(map[string]ExecuteDecisionRecord),
		steps:         make(map[string]StepExecutionRecord),
		reminders:     make(map[uint64]ReminderRecord),
		upgrades:      make(map[uint64]UpgradeRecord),
		notifications: make(map[string]NotificationRecord),
		receipts:      make(map[string]OperationReceiptRecord),
	}
}

// AutoMigrate 对内存存储为空操作。
func (m *MemoryStore) AutoMigrate(ctx context.Context) error {
	return ctx.Err()
}

func (m *MemoryStore) allocID() uint64 {
	m.nextID++
	return m.nextID
}

func compositeKey(parts ...string) string {
	var size int
	for _, p := range parts {
		size += len(p) + 1
	}
	buf := make([]byte, 0, size)
	for i, p := range parts {
		if i > 0 {
			buf = append(buf, 0)
		}
		buf = append(buf, p...)
	}
	return string(buf)
}

// GetOwner 按租户和告警 ID 查询处置归属记录。
func (m *MemoryStore) GetOwner(ctx context.Context, tenantID, alertID string) (ExecuteOwnerRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.owners[compositeKey(tenantID, alertID)]
	return rec, ok, nil
}

// SetOwnerIfAbsent 若该告警尚无归属则写入，否则返回已有归属。
func (m *MemoryStore) SetOwnerIfAbsent(ctx context.Context, record ExecuteOwnerRecord) (ExecuteOwnerRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Ownership); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.AlertID)
	if existing, ok := m.owners[key]; ok {
		return existing, false, nil
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	m.owners[key] = record
	return record, true, nil
}

// UpsertOwner 写入或更新告警处置归属。
func (m *MemoryStore) UpsertOwner(ctx context.Context, record ExecuteOwnerRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Ownership); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.AlertID)
	now := time.Now().UTC()
	if existing, ok := m.owners[key]; ok {
		existing.Ownership = record.Ownership
		if record.UpdatedAt.IsZero() {
			existing.UpdatedAt = now
		} else {
			existing.UpdatedAt = record.UpdatedAt.UTC()
		}
		m.owners[key] = existing
		return nil
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	m.owners[key] = record
	return nil
}

// GetDecision 按 (bk_tenant_id, action_id) 查询冻结决策。
func (m *MemoryStore) GetDecision(ctx context.Context, tenantID, actionID string) (ExecuteDecisionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, actionID); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.decisions[compositeKey(tenantID, actionID)]
	return rec, ok, nil
}

// GetLatestDecisionByAlert 查询某租户下某告警最近创建的冻结决策。
func (m *MemoryStore) GetLatestDecisionByAlert(ctx context.Context, tenantID, alertID string) (ExecuteDecisionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		latest ExecuteDecisionRecord
		found  bool
	)
	for _, rec := range m.decisions {
		if rec.BKTenantID != tenantID || rec.AlertID != alertID {
			continue
		}
		if !found || rec.ID > latest.ID {
			latest = rec
			found = true
		}
	}
	return latest, found, nil
}

// FreezeDecision 按 (bk_tenant_id, action_id) 原子冻结决策，已存在时直接复用原决策。
func (m *MemoryStore) FreezeDecision(ctx context.Context, record ExecuteDecisionRecord) (ExecuteDecisionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.ActionID, record.Status); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.ActionID)
	if existing, ok := m.decisions[key]; ok {
		return existing, false, nil
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	m.decisions[key] = record
	return record, true, nil
}

// UpdateDecisionStatus 更新冻结决策的执行状态，不修改已冻结计划内容。
func (m *MemoryStore) UpdateDecisionStatus(ctx context.Context, tenantID, actionID, status string, updatedAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(tenantID, actionID, status); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(tenantID, actionID)
	existing, ok := m.decisions[key]
	if !ok {
		return ErrNotFound
	}
	existing.Status = status
	if updatedAt.IsZero() {
		existing.UpdatedAt = time.Now().UTC()
	} else {
		existing.UpdatedAt = updatedAt.UTC()
	}
	m.decisions[key] = existing
	return nil
}

func cloneStep(rec StepExecutionRecord) StepExecutionRecord {
	rec.NextPollAt = cloneTimePtr(rec.NextPollAt)
	rec.TicketCompletionAt = cloneTimePtr(rec.TicketCompletionAt)
	rec.HealCompletionAt = cloneTimePtr(rec.HealCompletionAt)
	if rec.PendingOutcome != nil {
		outcome := *rec.PendingOutcome
		rec.PendingOutcome = &outcome
	}
	return rec
}

// CreateStepExecution 按 (bk_tenant_id, step_id) 幂等创建步骤执行意图。
func (m *MemoryStore) CreateStepExecution(ctx context.Context, record StepExecutionRecord) (StepExecutionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return StepExecutionRecord{}, false, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.StepID, record.ActionType, record.Status); err != nil {
		return StepExecutionRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.StepID)
	if existing, ok := m.steps[key]; ok {
		return cloneStep(existing), false, nil
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	record = cloneStep(record)
	m.steps[key] = record
	return cloneStep(record), true, nil
}

// GetStepExecution 按 (bk_tenant_id, step_id) 查询步骤记录。
func (m *MemoryStore) GetStepExecution(ctx context.Context, tenantID, stepID string) (StepExecutionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return StepExecutionRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, stepID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.steps[compositeKey(tenantID, stepID)]
	if !ok {
		return StepExecutionRecord{}, false, nil
	}
	return cloneStep(rec), true, nil
}

// GetStepExecutionByExternal 按租户与外部任务引用查询步骤记录。
func (m *MemoryStore) GetStepExecutionByExternal(ctx context.Context, tenantID, provider, externalID string) (StepExecutionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return StepExecutionRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, externalID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, rec := range m.steps {
		if rec.BKTenantID != tenantID || rec.ExternalID != externalID {
			continue
		}
		if provider != "" && rec.ExternalProvider != "" && rec.ExternalProvider != provider {
			continue
		}
		return cloneStep(rec), true, nil
	}
	return StepExecutionRecord{}, false, nil
}

// GetStepExecutionByOperation 按租户与幂等操作 ID 查询步骤记录。
func (m *MemoryStore) GetStepExecutionByOperation(ctx context.Context, tenantID, operationID string) (StepExecutionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return StepExecutionRecord{}, false, err
	}
	if err := requireNonEmpty(tenantID, operationID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, rec := range m.steps {
		if rec.BKTenantID == tenantID && rec.OperationID == operationID {
			return cloneStep(rec), true, nil
		}
	}
	return StepExecutionRecord{}, false, nil
}

// ListStepsByAlert 列出某告警的全部步骤记录（按 ID 升序）。
func (m *MemoryStore) ListStepsByAlert(ctx context.Context, tenantID, alertID string) ([]StepExecutionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StepExecutionRecord, 0)
	for _, rec := range m.steps {
		if rec.BKTenantID == tenantID && rec.AlertID == alertID {
			out = append(out, cloneStep(rec))
		}
	}
	slices.SortFunc(out, func(a, b StepExecutionRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// UpdateStepExecution 更新步骤执行状态、外部引用、重试次数与结果。
func (m *MemoryStore) UpdateStepExecution(ctx context.Context, record StepExecutionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(record.BKTenantID, record.StepID); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.StepID)
	existing, ok := m.steps[key]
	if !ok {
		return ErrNotFound
	}
	record.ID = existing.ID
	record.CreatedAt = existing.CreatedAt
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	m.steps[key] = cloneStep(record)
	return nil
}

// ListDueSteps 列出到期可推进/轮询的步骤，按租户、到期时间与 ID 稳定排序。
func (m *MemoryStore) ListDueSteps(ctx context.Context, tenantID, actionType string, statuses []string, dueBefore time.Time, limit int) ([]StepExecutionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit = normalizeLimit(limit)
	statusSet := make(map[string]struct{}, len(statuses))
	for _, s := range statuses {
		statusSet[s] = struct{}{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StepExecutionRecord, 0)
	for _, rec := range m.steps {
		if tenantID != "" && rec.BKTenantID != tenantID {
			continue
		}
		if actionType != "" && rec.ActionType != actionType {
			continue
		}
		if len(statusSet) > 0 {
			if _, ok := statusSet[rec.Status]; !ok {
				continue
			}
		}
		if rec.NextPollAt != nil && rec.NextPollAt.After(dueBefore) {
			continue
		}
		out = append(out, cloneStep(rec))
	}
	slices.SortFunc(out, func(a, b StepExecutionRecord) int {
		if c := cmp.Compare(a.BKTenantID, b.BKTenantID); c != 0 {
			return c
		}
		at := time.Time{}
		if a.NextPollAt != nil {
			at = *a.NextPollAt
		}
		bt := time.Time{}
		if b.NextPollAt != nil {
			bt = *b.NextPollAt
		}
		if c := at.Compare(bt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// CreateReminder 创建一条待办提醒记录。
func (m *MemoryStore) CreateReminder(ctx context.Context, record ReminderRecord) (ReminderRecord, error) {
	if err := ctx.Err(); err != nil {
		return ReminderRecord{}, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Kind); err != nil {
		return ReminderRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	m.reminders[record.ID] = record
	return record, nil
}

// ListDueReminders 列出已到期且仍激活的提醒记录。
func (m *MemoryStore) ListDueReminders(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]ReminderRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit = normalizeLimit(limit)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ReminderRecord, 0)
	for _, rec := range m.reminders {
		if tenantID != "" && rec.BKTenantID != tenantID {
			continue
		}
		if !rec.Active || rec.NextRemindAt.After(dueBefore) {
			continue
		}
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b ReminderRecord) int {
		if c := cmp.Compare(a.BKTenantID, b.BKTenantID); c != 0 {
			return c
		}
		if c := a.NextRemindAt.Compare(b.NextRemindAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListRemindersByAlert 查询某告警下的全部提醒记录。
func (m *MemoryStore) ListRemindersByAlert(ctx context.Context, tenantID, alertID string) ([]ReminderRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ReminderRecord, 0)
	for _, rec := range m.reminders {
		if rec.BKTenantID == tenantID && rec.AlertID == alertID {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b ReminderRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// UpdateReminder 更新提醒进度与下次提醒时间。
func (m *MemoryStore) UpdateReminder(ctx context.Context, record ReminderRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(record.BKTenantID); err != nil || record.ID == 0 {
		return ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.reminders[record.ID]
	if !ok || existing.BKTenantID != record.BKTenantID {
		return ErrNotFound
	}
	record.CreatedAt = existing.CreatedAt
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	m.reminders[record.ID] = record
	return nil
}

// CancelRemindersByAlert 取消指定告警下匹配类型的所有激活提醒；kinds 为空时取消全部类型。
func (m *MemoryStore) CancelRemindersByAlert(ctx context.Context, tenantID, alertID string, kinds []string, updatedAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return err
	}
	kindSet := make(map[string]struct{}, len(kinds))
	for _, k := range kinds {
		kindSet[k] = struct{}{}
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rec := range m.reminders {
		if rec.BKTenantID != tenantID || rec.AlertID != alertID || !rec.Active {
			continue
		}
		if len(kindSet) > 0 {
			if _, ok := kindSet[rec.Kind]; !ok {
				continue
			}
		}
		rec.Active = false
		rec.UpdatedAt = updatedAt.UTC()
		m.reminders[id] = rec
	}
	return nil
}

// CreateUpgrade 创建一条超时升级记录。
func (m *MemoryStore) CreateUpgrade(ctx context.Context, record UpgradeRecord) (UpgradeRecord, error) {
	if err := ctx.Err(); err != nil {
		return UpgradeRecord{}, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID); err != nil {
		return UpgradeRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	record.ID = m.allocID()
	m.upgrades[record.ID] = record
	return record, nil
}

// ListDueUpgrades 列出到期且未触发未取消的超时升级记录。
func (m *MemoryStore) ListDueUpgrades(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]UpgradeRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit = normalizeLimit(limit)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]UpgradeRecord, 0)
	for _, rec := range m.upgrades {
		if tenantID != "" && rec.BKTenantID != tenantID {
			continue
		}
		if rec.Triggered || rec.Cancelled || rec.UpgradeAt.After(dueBefore) {
			continue
		}
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b UpgradeRecord) int {
		if c := cmp.Compare(a.BKTenantID, b.BKTenantID); c != 0 {
			return c
		}
		if c := a.UpgradeAt.Compare(b.UpgradeAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListUpgradesByAlert 查询某告警的全部超时升级计划。
func (m *MemoryStore) ListUpgradesByAlert(ctx context.Context, tenantID, alertID string) ([]UpgradeRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]UpgradeRecord, 0)
	for _, rec := range m.upgrades {
		if rec.BKTenantID == tenantID && rec.AlertID == alertID {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b UpgradeRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// MarkUpgradeTriggered 条件标记超时升级已触发，仅未触发且未取消时返回 true。
func (m *MemoryStore) MarkUpgradeTriggered(ctx context.Context, tenantID string, id uint64, updatedAt time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := requireNonEmpty(tenantID); err != nil || id == 0 {
		return false, ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.upgrades[id]
	if !ok || rec.BKTenantID != tenantID || rec.Triggered || rec.Cancelled {
		return false, nil
	}
	rec.Triggered = true
	if updatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	} else {
		rec.UpdatedAt = updatedAt.UTC()
	}
	m.upgrades[id] = rec
	return true, nil
}

// CancelUpgradesByAlert 取消告警名下所有尚未触发的超时升级计划。
func (m *MemoryStore) CancelUpgradesByAlert(ctx context.Context, tenantID, alertID string, updatedAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rec := range m.upgrades {
		if rec.BKTenantID != tenantID || rec.AlertID != alertID || rec.Triggered || rec.Cancelled {
			continue
		}
		rec.Cancelled = true
		rec.UpdatedAt = updatedAt.UTC()
		m.upgrades[id] = rec
	}
	return nil
}

func cloneNotification(rec NotificationRecord) NotificationRecord {
	rec.NextRetryAt = cloneTimePtr(rec.NextRetryAt)
	rec.SentAt = cloneTimePtr(rec.SentAt)
	return rec
}

// EnqueueNotification 按 (bk_tenant_id, delivery_key) 幂等登记通知外发任务。
func (m *MemoryStore) EnqueueNotification(ctx context.Context, record NotificationRecord) (NotificationRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return NotificationRecord{}, false, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.DeliveryKey, record.Channel, record.Recipient); err != nil {
		return NotificationRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.DeliveryKey)
	if existing, ok := m.notifications[key]; ok {
		return cloneNotification(existing), false, nil
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	if record.Status == "" {
		record.Status = "pending"
	}
	if record.MaxRetries <= 0 {
		record.MaxRetries = 3
	}
	record.ID = m.allocID()
	record = cloneNotification(record)
	m.notifications[key] = record
	return cloneNotification(record), true, nil
}

// ListDueNotifications 列出待发送或已到重试时间的通知记录。
func (m *MemoryStore) ListDueNotifications(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]NotificationRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit = normalizeLimit(limit)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]NotificationRecord, 0)
	for _, rec := range m.notifications {
		if tenantID != "" && rec.BKTenantID != tenantID {
			continue
		}
		if rec.Status != "pending" && rec.Status != "failed" &&
			((rec.Status != "sent" && rec.Status != "exhausted") || rec.NextRetryAt == nil) {
			continue
		}
		if rec.NextRetryAt != nil && rec.NextRetryAt.After(dueBefore) {
			continue
		}
		out = append(out, cloneNotification(rec))
	}
	slices.SortFunc(out, func(a, b NotificationRecord) int {
		if c := cmp.Compare(a.BKTenantID, b.BKTenantID); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListNotificationsByAlert 查询某告警的全部通知送达审计记录。
func (m *MemoryStore) ListNotificationsByAlert(ctx context.Context, tenantID, alertID string) ([]NotificationRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]NotificationRecord, 0)
	for _, rec := range m.notifications {
		if rec.BKTenantID == tenantID && rec.AlertID == alertID {
			out = append(out, cloneNotification(rec))
		}
	}
	slices.SortFunc(out, func(a, b NotificationRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// UpdateNotification 更新通知送达状态、重试次数和错误信息。
func (m *MemoryStore) UpdateNotification(ctx context.Context, record NotificationRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := requireNonEmpty(record.BKTenantID, record.DeliveryKey); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.DeliveryKey)
	existing, ok := m.notifications[key]
	if !ok {
		return ErrNotFound
	}
	record.ID = existing.ID
	record.CreatedAt = existing.CreatedAt
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	m.notifications[key] = cloneNotification(record)
	return nil
}

// RecordReceipt 原子登记操作或回调回执，用于幂等去重与同键异参检测。
func (m *MemoryStore) RecordReceipt(ctx context.Context, record OperationReceiptRecord) (OperationReceiptRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return OperationReceiptRecord{}, false, err
	}
	if err := requireNonEmpty(record.BKTenantID, record.Scope, record.ReceiptKey); err != nil {
		return OperationReceiptRecord{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.Scope, record.ReceiptKey)
	if existing, ok := m.receipts[key]; ok {
		return existing, false, nil
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = time.Now().UTC()
	}
	record.ID = m.allocID()
	m.receipts[key] = record
	return record, true, nil
}

func (m *MemoryStore) CompleteReceipt(ctx context.Context, record OperationReceiptRecord, resultJSON string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := compositeKey(record.BKTenantID, record.Scope, record.ReceiptKey)
	if existing, ok := m.receipts[key]; ok && existing.ID == record.ID && existing.RequestDigest == record.RequestDigest && existing.ResultJSON == record.ResultJSON {
		existing.ResultJSON = resultJSON
		m.receipts[key] = existing
	}
	return nil
}

func (m *MemoryStore) ListPendingReceipts(ctx context.Context, scope string, afterID uint64, limit int) ([]OperationReceiptRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var records []OperationReceiptRecord
	for _, record := range m.receipts {
		if record.ID > afterID && record.Scope == scope && record.RequestJSON != "" && record.ResultJSON == "" {
			records = append(records, record)
		}
	}
	slices.SortFunc(records, func(a, b OperationReceiptRecord) int { return cmp.Compare(a.ID, b.ID) })
	return records[:min(len(records), normalizeLimit(limit))], nil
}

var _ Store = (*MemoryStore)(nil)
