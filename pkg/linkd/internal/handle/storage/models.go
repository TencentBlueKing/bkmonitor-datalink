// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package storage 实现 Linkd 2.0 Handle 进程的持久化模型、存储接口以及 Memory / GORM MySQL 双适配器。
// 所有业务数据严格按 bk_tenant_id 隔离，并由唯一约束保障幂等冻结与去重语义。
package storage

import (
	"context"
	"errors"
	"strings"
	"time"
)

var (
	// ErrInvalidInput 表示缺少必填的租户或业务身份标识。
	ErrInvalidInput = errors.New("handle storage: invalid input")
	// ErrNotFound 表示目标持久化记录不存在。
	ErrNotFound = errors.New("handle storage: record not found")
)

// ExecuteOwnerRecord 记录单条告警的处置归属方，确保灰度切流期间在途告警由唯一执行方自然收尾。
type ExecuteOwnerRecord struct {
	ID         uint64    `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID string    `gorm:"column:bk_tenant_id;type:varchar(64);not null;uniqueIndex:uk_handle_owner_tenant_alert,priority:1"`
	AlertID    string    `gorm:"column:alert_id;type:varchar(128);not null;uniqueIndex:uk_handle_owner_tenant_alert,priority:2"`
	Ownership  string    `gorm:"column:ownership;type:varchar(32);not null"`
	CreatedAt  time.Time `gorm:"column:created_at;not null"`
	UpdatedAt  time.Time `gorm:"column:updated_at;not null"`
}

// TableName 返回归属表的固定物理表名。
func (ExecuteOwnerRecord) TableName() string { return "handle_execute_owners" }

// ExecuteDecisionRecord 持久化单次处置触发的仲裁与冻结决策。
// (bk_tenant_id, action_id) 唯一索引保障同一次触发重放时直接复用已冻结计划，不重复执行外部动作。
type ExecuteDecisionRecord struct {
	ID             uint64    `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID     string    `gorm:"column:bk_tenant_id;type:varchar(64);not null;uniqueIndex:uk_handle_decision_tenant_action,priority:1;index:idx_handle_decision_tenant_alert,priority:1"`
	AlertID        string    `gorm:"column:alert_id;type:varchar(128);not null;index:idx_handle_decision_tenant_alert,priority:2"`
	ActionID       string    `gorm:"column:action_id;type:varchar(128);not null;uniqueIndex:uk_handle_decision_tenant_action,priority:2"`
	ExecuteKey     string    `gorm:"column:execute_key;type:varchar(64);not null;index:idx_handle_decision_execute_key"`
	Matched        bool      `gorm:"column:matched;not null;default:false"`
	PolicyID       string    `gorm:"column:policy_id;type:varchar(80);not null;default:''"`
	PolicyVersion  int64     `gorm:"column:policy_version;not null;default:0"`
	RuleID         string    `gorm:"column:rule_id;type:varchar(128);not null;default:''"`
	Priority       int       `gorm:"column:priority;not null;default:0"`
	Action         string    `gorm:"column:action;type:varchar(32);not null;default:''"`
	FrozenPlanJSON string    `gorm:"column:frozen_plan_json;type:longtext;not null"`
	Status         string    `gorm:"column:status;type:varchar(32);not null"`
	CreatedAt      time.Time `gorm:"column:created_at;not null"`
	UpdatedAt      time.Time `gorm:"column:updated_at;not null"`
}

// TableName 返回冻结决策表的固定物理表名。
func (ExecuteDecisionRecord) TableName() string { return "handle_execute_decisions" }

// StepExecutionRecord 记录工单、自愈或辅助分析等外部原子步骤的执行意图、外部引用、重试进度与结果。
type StepExecutionRecord struct {
	ID                  uint64     `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID          string     `gorm:"column:bk_tenant_id;type:varchar(64);not null;uniqueIndex:uk_handle_step_tenant_step,priority:1;index:idx_handle_step_alert,priority:1;index:idx_handle_step_poll,priority:1;index:idx_handle_step_ext,priority:1"`
	AlertID             string     `gorm:"column:alert_id;type:varchar(128);not null;index:idx_handle_step_alert,priority:2"`
	ActionID            string     `gorm:"column:action_id;type:varchar(128);not null;index:idx_handle_step_action"`
	StepID              string     `gorm:"column:step_id;type:varchar(128);not null;uniqueIndex:uk_handle_step_tenant_step,priority:2"`
	OperationID         string     `gorm:"column:operation_id;type:varchar(128);not null;index:idx_handle_step_op"`
	ActionType          string     `gorm:"column:action_type;type:varchar(32);not null;index:idx_handle_step_poll,priority:2"`
	PluginName          string     `gorm:"column:plugin_name;type:varchar(128);not null;default:''"`
	PluginVersion       string     `gorm:"column:plugin_version;type:varchar(64);not null;default:''"`
	ExternalProvider    string     `gorm:"column:external_provider;type:varchar(64);not null;default:'';index:idx_handle_step_ext,priority:2"`
	ExternalID          string     `gorm:"column:external_id;type:varchar(128);not null;default:'';index:idx_handle_step_ext,priority:3"`
	ExternalURL         string     `gorm:"column:external_url;type:varchar(512);not null;default:''"`
	ApprovalRecordID    string     `gorm:"column:approval_record_id;type:varchar(128);not null;default:''"`
	ApprovalOperator    string     `gorm:"column:approval_operator;type:varchar(256);not null;default:''"`
	ApprovalOperationID string     `gorm:"column:approval_operation_id;type:varchar(128);not null;default:''"`
	HealCompletionAt    *time.Time `gorm:"column:heal_completion_at"`
	Status              string     `gorm:"column:status;type:varchar(32);not null;index:idx_handle_step_poll,priority:3"`
	RetryCount          int        `gorm:"column:retry_count;not null;default:0"`
	MaxRetries          int        `gorm:"column:max_retries;not null;default:0"`
	CloseOnFinish       bool       `gorm:"column:close_on_finish;not null;default:false"`
	TicketCompletionAt  *time.Time `gorm:"column:ticket_completion_at"`
	ParamsJSON          string     `gorm:"column:params_json;type:longtext;not null"`
	ResultJSON          string     `gorm:"column:result_json;type:longtext;not null"`
	PendingOutcome      *string    `gorm:"column:pending_outcome;type:longtext"`
	ErrorMsg            string     `gorm:"column:error_msg;type:text;not null"`
	NextPollAt          *time.Time `gorm:"column:next_poll_at;index:idx_handle_step_poll,priority:4"`
	CreatedAt           time.Time  `gorm:"column:created_at;not null"`
	UpdatedAt           time.Time  `gorm:"column:updated_at;not null"`
}

// TableName 返回步骤执行记录表的固定物理表名。
func (StepExecutionRecord) TableName() string { return "handle_step_executions" }

// ReminderRecord 记录延迟首发、未响应周期提醒与未关闭周期提醒计划。
type ReminderRecord struct {
	ID              uint64    `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID      string    `gorm:"column:bk_tenant_id;type:varchar(64);not null;index:idx_handle_reminder_due,priority:1;index:idx_handle_reminder_alert,priority:1"`
	AlertID         string    `gorm:"column:alert_id;type:varchar(128);not null;index:idx_handle_reminder_alert,priority:2"`
	ActionID        string    `gorm:"column:action_id;type:varchar(128);not null;default:''"`
	Kind            string    `gorm:"column:kind;type:varchar(32);not null"`
	IntervalMinutes int       `gorm:"column:interval_minutes;not null;default:0"`
	NextRemindAt    time.Time `gorm:"column:next_remind_at;not null;index:idx_handle_reminder_due,priority:3"`
	Active          bool      `gorm:"column:active;not null;default:true;index:idx_handle_reminder_due,priority:2"`
	Count           int       `gorm:"column:count;not null;default:0"`
	PayloadJSON     string    `gorm:"column:payload_json;type:longtext;not null"`
	CreatedAt       time.Time `gorm:"column:created_at;not null"`
	UpdatedAt       time.Time `gorm:"column:updated_at;not null"`
}

// TableName 返回待办提醒表的固定物理表名。
func (ReminderRecord) TableName() string { return "handle_reminders" }

// UpgradeRecord 记录告警分派后的超时升级计划与执行状态。
type UpgradeRecord struct {
	ID                  uint64    `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID          string    `gorm:"column:bk_tenant_id;type:varchar(64);not null;index:idx_handle_upgrade_due,priority:1;index:idx_handle_upgrade_alert,priority:1"`
	AlertID             string    `gorm:"column:alert_id;type:varchar(128);not null;index:idx_handle_upgrade_alert,priority:2"`
	ActionID            string    `gorm:"column:action_id;type:varchar(128);not null;default:''"`
	AfterMinutes        int       `gorm:"column:after_minutes;not null"`
	UpgradeAt           time.Time `gorm:"column:upgrade_at;not null;index:idx_handle_upgrade_due,priority:4"`
	TargetAssigneesJSON string    `gorm:"column:target_assignees_json;type:longtext;not null"`
	Triggered           bool      `gorm:"column:triggered;not null;default:false;index:idx_handle_upgrade_due,priority:2"`
	Cancelled           bool      `gorm:"column:cancelled;not null;default:false;index:idx_handle_upgrade_due,priority:3"`
	CreatedAt           time.Time `gorm:"column:created_at;not null"`
	UpdatedAt           time.Time `gorm:"column:updated_at;not null"`
}

// TableName 返回超时升级表的固定物理表名。
func (UpgradeRecord) TableName() string { return "handle_upgrades" }

// NotificationRecord 记录细粒度通知送达审计与局部重试状态。
// (bk_tenant_id, delivery_key) 唯一索引保障同一场景、轮次、渠道、收件人不重复发送。
type NotificationRecord struct {
	ID          uint64     `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID  string     `gorm:"column:bk_tenant_id;type:varchar(64);not null;uniqueIndex:uk_handle_notify_delivery_key,priority:1;index:idx_handle_notify_alert,priority:1;index:idx_handle_notify_retry,priority:1"`
	AlertID     string     `gorm:"column:alert_id;type:varchar(128);not null;index:idx_handle_notify_alert,priority:2"`
	ActionID    string     `gorm:"column:action_id;type:varchar(128);not null;default:''"`
	DeliveryKey string     `gorm:"column:delivery_key;type:varchar(191);not null;uniqueIndex:uk_handle_notify_delivery_key,priority:2"`
	Scene       string     `gorm:"column:scene;type:varchar(64);not null"`
	Round       int        `gorm:"column:round;not null;default:1"`
	Channel     string     `gorm:"column:channel;type:varchar(64);not null"`
	Recipient   string     `gorm:"column:recipient;type:varchar(191);not null"`
	PayloadJSON string     `gorm:"column:payload_json;type:longtext;not null"`
	Status      string     `gorm:"column:status;type:varchar(32);not null;index:idx_handle_notify_retry,priority:2"`
	RetryCount  int        `gorm:"column:retry_count;not null;default:0"`
	MaxRetries  int        `gorm:"column:max_retries;not null;default:3"`
	LastError   string     `gorm:"column:last_error;type:text;not null"`
	NextRetryAt *time.Time `gorm:"column:next_retry_at;index:idx_handle_notify_retry,priority:3"`
	SentAt      *time.Time `gorm:"column:sent_at"`
	CreatedAt   time.Time  `gorm:"column:created_at;not null"`
	UpdatedAt   time.Time  `gorm:"column:updated_at;not null"`
}

// TableName 返回通知送达审计表的固定物理表名。
func (NotificationRecord) TableName() string { return "handle_notifications" }

// OperationReceiptRecord 记录人工操作与外部回调的幂等回执，用于去重及同键异参冲突检测。
type OperationReceiptRecord struct {
	ID            uint64    `gorm:"column:id;primaryKey;autoIncrement"`
	BKTenantID    string    `gorm:"column:bk_tenant_id;type:varchar(64);not null;uniqueIndex:uk_handle_receipt_tenant_scope_key,priority:1"`
	Scope         string    `gorm:"column:scope;type:varchar(32);not null;uniqueIndex:uk_handle_receipt_tenant_scope_key,priority:2"`
	ReceiptKey    string    `gorm:"column:receipt_key;type:varchar(191);not null;uniqueIndex:uk_handle_receipt_tenant_scope_key,priority:3"`
	RequestDigest string    `gorm:"column:request_digest;type:varchar(64);not null"`
	RequestJSON   string    `gorm:"column:request_json;type:longtext"`
	ResultJSON    string    `gorm:"column:result_json;type:longtext"`
	CreatedAt     time.Time `gorm:"column:created_at;not null"`
}

// TableName 返回操作幂等回执表的固定物理表名。
func (OperationReceiptRecord) TableName() string { return "handle_operation_receipts" }

// AllModels 返回供 GORM AutoMigrate 注册的全部持久化表模型。
func AllModels() []any {
	return []any{
		&ExecuteOwnerRecord{},
		&ExecuteDecisionRecord{},
		&StepExecutionRecord{},
		&ReminderRecord{},
		&UpgradeRecord{},
		&NotificationRecord{},
		&OperationReceiptRecord{},
	}
}

// Store 定义 Handle 进程持久化存储的完整契约，同时由 MemoryStore 和 GORMStore 实现。
type Store interface {
	AutoMigrate(ctx context.Context) error

	GetOwner(ctx context.Context, tenantID, alertID string) (ExecuteOwnerRecord, bool, error)
	SetOwnerIfAbsent(ctx context.Context, record ExecuteOwnerRecord) (ExecuteOwnerRecord, bool, error)
	UpsertOwner(ctx context.Context, record ExecuteOwnerRecord) error

	GetDecision(ctx context.Context, tenantID, actionID string) (ExecuteDecisionRecord, bool, error)
	GetLatestDecisionByAlert(ctx context.Context, tenantID, alertID string) (ExecuteDecisionRecord, bool, error)
	// FreezeDecision 以 (bk_tenant_id, action_id) 为幂等键原子写入冻结决策。
	// 若已存在则返回已有记录和 created=false，绝不覆写已冻结内容。
	FreezeDecision(ctx context.Context, record ExecuteDecisionRecord) (ExecuteDecisionRecord, bool, error)
	UpdateDecisionStatus(ctx context.Context, tenantID, actionID, status string, updatedAt time.Time) error

	CreateStepExecution(ctx context.Context, record StepExecutionRecord) (StepExecutionRecord, bool, error)
	GetStepExecution(ctx context.Context, tenantID, stepID string) (StepExecutionRecord, bool, error)
	GetStepExecutionByExternal(ctx context.Context, tenantID, provider, externalID string) (StepExecutionRecord, bool, error)
	GetStepExecutionByOperation(ctx context.Context, tenantID, operationID string) (StepExecutionRecord, bool, error)
	ListStepsByAlert(ctx context.Context, tenantID, alertID string) ([]StepExecutionRecord, error)
	UpdateStepExecution(ctx context.Context, record StepExecutionRecord) error
	// ListDueSteps 领取到期可轮询或重试的步骤；tenantID 为空时按租户与时间序有界扫描。
	ListDueSteps(ctx context.Context, tenantID, actionType string, statuses []string, dueBefore time.Time, limit int) ([]StepExecutionRecord, error)

	CreateReminder(ctx context.Context, record ReminderRecord) (ReminderRecord, error)
	ListDueReminders(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]ReminderRecord, error)
	ListRemindersByAlert(ctx context.Context, tenantID, alertID string) ([]ReminderRecord, error)
	UpdateReminder(ctx context.Context, record ReminderRecord) error
	CancelRemindersByAlert(ctx context.Context, tenantID, alertID string, kinds []string, updatedAt time.Time) error

	CreateUpgrade(ctx context.Context, record UpgradeRecord) (UpgradeRecord, error)
	ListDueUpgrades(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]UpgradeRecord, error)
	ListUpgradesByAlert(ctx context.Context, tenantID, alertID string) ([]UpgradeRecord, error)
	// MarkUpgradeTriggered 使用条件更新将未触发且未取消的升级记录标记为已触发，避免并发重复升级。
	MarkUpgradeTriggered(ctx context.Context, tenantID string, id uint64, updatedAt time.Time) (bool, error)
	CancelUpgradesByAlert(ctx context.Context, tenantID, alertID string, updatedAt time.Time) error

	EnqueueNotification(ctx context.Context, record NotificationRecord) (NotificationRecord, bool, error)
	ListDueNotifications(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]NotificationRecord, error)
	ListNotificationsByAlert(ctx context.Context, tenantID, alertID string) ([]NotificationRecord, error)
	UpdateNotification(ctx context.Context, record NotificationRecord) error

	// RecordReceipt 以 (bk_tenant_id, scope, receipt_key) 原子登记操作或回调回执。
	RecordReceipt(ctx context.Context, record OperationReceiptRecord) (OperationReceiptRecord, bool, error)
	CompleteReceipt(ctx context.Context, record OperationReceiptRecord, resultJSON string) error
	ListPendingReceipts(ctx context.Context, scope string, afterID uint64, limit int) ([]OperationReceiptRecord, error)
}

func requireNonEmpty(values ...string) error {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return ErrInvalidInput
		}
	}
	return nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return 64
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

func cloneTimePtr(src *time.Time) *time.Time {
	if src == nil {
		return nil
	}
	t := src.UTC()
	return &t
}
