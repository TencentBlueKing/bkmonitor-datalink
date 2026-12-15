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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	defaultMySQLMaxOpenConns    = 32
	defaultMySQLMaxIdleConns    = 8
	defaultMySQLConnMaxLifetime = 30 * time.Minute
	mysqlErrDuplicateEntry      = 1062
)

// MySQLOptions 配置 GORM MySQL 连接池参数。
type MySQLOptions struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	SkipAutoMigrate bool
}

// GORMStore 是基于 GORM 的关系型持久化实现，生产默认对接 MySQL。
// 所有读写方法均以 bk_tenant_id 作为显式过滤或唯一键条件。
type GORMStore struct {
	db    *gorm.DB
	sqlDB *sql.DB
}

// NewGORMStore 使用调用方已打开的 *gorm.DB 构造 GORMStore。
func NewGORMStore(db *gorm.DB) (*GORMStore, error) {
	if db == nil {
		return nil, fmt.Errorf("handle storage: gorm db must not be nil")
	}
	return &GORMStore{db: db}, nil
}

// OpenMySQL 打开 MySQL 连接、探活并按配置执行 AutoMigrate。
func OpenMySQL(ctx context.Context, dsn string, opts MySQLOptions) (*GORMStore, error) {
	if ctx == nil {
		return nil, fmt.Errorf("handle storage: context must not be nil")
	}
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, fmt.Errorf("handle storage: mysql dsn is required")
	}
	parsed, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("handle storage: invalid mysql dsn")
	}
	parsed.ParseTime = true
	if parsed.Loc == nil {
		parsed.Loc = time.UTC
	}

	sqlDB, err := sql.Open("mysql", parsed.FormatDSN())
	if err != nil {
		return nil, fmt.Errorf("handle storage: open mysql: %w", err)
	}
	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = defaultMySQLMaxOpenConns
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = defaultMySQLMaxIdleConns
	}
	lifetime := opts.ConnMaxLifetime
	if lifetime <= 0 {
		lifetime = defaultMySQLConnMaxLifetime
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(lifetime)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("handle storage: ping mysql: %w", err)
	}

	gormDB, err := gorm.Open(
		gormmysql.New(gormmysql.Config{Conn: sqlDB}),
		&gorm.Config{
			DisableAutomaticPing: true,
			TranslateError:       true,
			Logger:               logger.Default.LogMode(logger.Silent),
		},
	)
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("handle storage: initialize gorm: %w", err)
	}

	store := &GORMStore{db: gormDB, sqlDB: sqlDB}
	if !opts.SkipAutoMigrate {
		if err := store.AutoMigrate(ctx); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("handle storage: auto migrate: %w", err)
		}
	}
	return store, nil
}

// Close 释放由 OpenMySQL 创建的底层连接池。
func (s *GORMStore) Close() error {
	if s.sqlDB != nil {
		return s.sqlDB.Close()
	}
	return nil
}

// DB 返回底层 *gorm.DB，供测试或只读诊断使用。
func (s *GORMStore) DB() *gorm.DB {
	return s.db
}

// AutoMigrate 自动创建或补齐 handle 进程所需的全部表和索引。
func (s *GORMStore) AutoMigrate(ctx context.Context) error {
	return s.db.WithContext(ctx).AutoMigrate(AllModels()...)
}

// GetOwner 按租户和告警 ID 查询处置归属。
func (s *GORMStore) GetOwner(ctx context.Context, tenantID, alertID string) (ExecuteOwnerRecord, bool, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	var rec ExecuteOwnerRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ExecuteOwnerRecord{}, false, nil
	}
	if err != nil {
		return ExecuteOwnerRecord{}, false, fmt.Errorf("get handle owner: %w", err)
	}
	return rec, true, nil
}

// SetOwnerIfAbsent 利用 (bk_tenant_id, alert_id) 唯一键实现并发安全的首次归属锁定。
func (s *GORMStore) SetOwnerIfAbsent(ctx context.Context, record ExecuteOwnerRecord) (ExecuteOwnerRecord, bool, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Ownership); err != nil {
		return ExecuteOwnerRecord{}, false, err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	err := s.db.WithContext(ctx).Create(&record).Error
	if err == nil {
		return record, true, nil
	}
	if isDuplicateKeyError(err) {
		existing, found, getErr := s.GetOwner(ctx, record.BKTenantID, record.AlertID)
		if getErr != nil {
			return ExecuteOwnerRecord{}, false, getErr
		}
		if found {
			return existing, false, nil
		}
	}
	return ExecuteOwnerRecord{}, false, fmt.Errorf("set handle owner: %w", err)
}

// UpsertOwner 写入或更新告警处置归属。
func (s *GORMStore) UpsertOwner(ctx context.Context, record ExecuteOwnerRecord) error {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Ownership); err != nil {
		return err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = now
	}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "bk_tenant_id"}, {Name: "alert_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"ownership", "updated_at"}),
	}).Create(&record).Error
	if err != nil {
		return fmt.Errorf("upsert handle owner: %w", err)
	}
	return nil
}

// GetDecision 按 (bk_tenant_id, action_id) 查询已冻结决策。
func (s *GORMStore) GetDecision(ctx context.Context, tenantID, actionID string) (ExecuteDecisionRecord, bool, error) {
	if err := requireNonEmpty(tenantID, actionID); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	var rec ExecuteDecisionRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND action_id = ?", tenantID, actionID).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ExecuteDecisionRecord{}, false, nil
	}
	if err != nil {
		return ExecuteDecisionRecord{}, false, fmt.Errorf("get handle decision: %w", err)
	}
	return rec, true, nil
}

// GetLatestDecisionByAlert 查询某租户某告警最近一次冻结的决策。
func (s *GORMStore) GetLatestDecisionByAlert(ctx context.Context, tenantID, alertID string) (ExecuteDecisionRecord, bool, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	var rec ExecuteDecisionRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		Order("id DESC").
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ExecuteDecisionRecord{}, false, nil
	}
	if err != nil {
		return ExecuteDecisionRecord{}, false, fmt.Errorf("get latest handle decision: %w", err)
	}
	return rec, true, nil
}

// FreezeDecision 利用 (bk_tenant_id, action_id) 唯一键条件落盘冻结决策；
// 若并发写入或消息重投触发唯一键冲突，直接回读已冻结记录并返回 created=false。
func (s *GORMStore) FreezeDecision(ctx context.Context, record ExecuteDecisionRecord) (ExecuteDecisionRecord, bool, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.ActionID, record.Status); err != nil {
		return ExecuteDecisionRecord{}, false, err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	err := s.db.WithContext(ctx).Create(&record).Error
	if err == nil {
		return record, true, nil
	}
	if isDuplicateKeyError(err) {
		existing, found, getErr := s.GetDecision(ctx, record.BKTenantID, record.ActionID)
		if getErr != nil {
			return ExecuteDecisionRecord{}, false, getErr
		}
		if found {
			return existing, false, nil
		}
	}
	return ExecuteDecisionRecord{}, false, fmt.Errorf("freeze handle decision: %w", err)
}

// UpdateDecisionStatus 更新冻结决策状态。
func (s *GORMStore) UpdateDecisionStatus(ctx context.Context, tenantID, actionID, status string, updatedAt time.Time) error {
	if err := requireNonEmpty(tenantID, actionID, status); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res := s.db.WithContext(ctx).
		Model(&ExecuteDecisionRecord{}).
		Where("bk_tenant_id = ? AND action_id = ?", tenantID, actionID).
		Updates(map[string]any{"status": status, "updated_at": updatedAt.UTC()})
	if res.Error != nil {
		return fmt.Errorf("update handle decision status: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateStepExecution 按 (bk_tenant_id, step_id) 幂等持久化步骤意图。
func (s *GORMStore) CreateStepExecution(ctx context.Context, record StepExecutionRecord) (StepExecutionRecord, bool, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.StepID, record.ActionType, record.Status); err != nil {
		return StepExecutionRecord{}, false, err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	err := s.db.WithContext(ctx).Create(&record).Error
	if err == nil {
		return record, true, nil
	}
	if isDuplicateKeyError(err) {
		existing, found, getErr := s.GetStepExecution(ctx, record.BKTenantID, record.StepID)
		if getErr != nil {
			return StepExecutionRecord{}, false, getErr
		}
		if found {
			return existing, false, nil
		}
	}
	return StepExecutionRecord{}, false, fmt.Errorf("create handle step execution: %w", err)
}

// GetStepExecution 按 (bk_tenant_id, step_id) 查询步骤执行记录。
func (s *GORMStore) GetStepExecution(ctx context.Context, tenantID, stepID string) (StepExecutionRecord, bool, error) {
	if err := requireNonEmpty(tenantID, stepID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	var rec StepExecutionRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND step_id = ?", tenantID, stepID).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StepExecutionRecord{}, false, nil
	}
	if err != nil {
		return StepExecutionRecord{}, false, fmt.Errorf("get handle step execution: %w", err)
	}
	return rec, true, nil
}

// GetStepExecutionByExternal 按租户和外部引用查找步骤记录。
func (s *GORMStore) GetStepExecutionByExternal(ctx context.Context, tenantID, provider, externalID string) (StepExecutionRecord, bool, error) {
	if err := requireNonEmpty(tenantID, externalID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	query := s.db.WithContext(ctx).Where("bk_tenant_id = ? AND external_id = ?", tenantID, externalID)
	if provider != "" {
		query = query.Where("(external_provider = '' OR external_provider = ?)", provider)
	}
	var rec StepExecutionRecord
	err := query.Order("id DESC").First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StepExecutionRecord{}, false, nil
	}
	if err != nil {
		return StepExecutionRecord{}, false, fmt.Errorf("get handle step by external id: %w", err)
	}
	return rec, true, nil
}

// GetStepExecutionByOperation 按租户和幂等操作 ID 查询步骤记录。
func (s *GORMStore) GetStepExecutionByOperation(ctx context.Context, tenantID, operationID string) (StepExecutionRecord, bool, error) {
	if err := requireNonEmpty(tenantID, operationID); err != nil {
		return StepExecutionRecord{}, false, err
	}
	var rec StepExecutionRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND operation_id = ?", tenantID, operationID).
		Order("id DESC").
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StepExecutionRecord{}, false, nil
	}
	if err != nil {
		return StepExecutionRecord{}, false, fmt.Errorf("get handle step by operation id: %w", err)
	}
	return rec, true, nil
}

// ListStepsByAlert 列出某告警下的全部步骤记录。
func (s *GORMStore) ListStepsByAlert(ctx context.Context, tenantID, alertID string) ([]StepExecutionRecord, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	var records []StepExecutionRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		Order("id ASC").
		Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list handle steps by alert: %w", err)
	}
	return records, nil
}

// UpdateStepExecution 更新步骤状态、外部引用、重试进度与结果。
func (s *GORMStore) UpdateStepExecution(ctx context.Context, record StepExecutionRecord) error {
	if err := requireNonEmpty(record.BKTenantID, record.StepID); err != nil {
		return err
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	res := s.db.WithContext(ctx).
		Model(&StepExecutionRecord{}).
		Where("bk_tenant_id = ? AND step_id = ?", record.BKTenantID, record.StepID).
		Updates(map[string]any{
			"external_provider":     record.ExternalProvider,
			"external_id":           record.ExternalID,
			"external_url":          record.ExternalURL,
			"approval_record_id":    record.ApprovalRecordID,
			"status":                record.Status,
			"retry_count":           record.RetryCount,
			"max_retries":           record.MaxRetries,
			"close_on_finish":       record.CloseOnFinish,
			"ticket_completion_at":  record.TicketCompletionAt,
			"heal_completion_at":    record.HealCompletionAt,
			"approval_operator":     record.ApprovalOperator,
			"approval_operation_id": record.ApprovalOperationID,
			"pending_outcome":       record.PendingOutcome,
			"params_json":           record.ParamsJSON,
			"result_json":           record.ResultJSON,
			"error_msg":             record.ErrorMsg,
			"next_poll_at":          record.NextPollAt,
			"updated_at":            record.UpdatedAt.UTC(),
		})
	if res.Error != nil {
		return fmt.Errorf("update handle step execution: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListDueSteps 列出到期可轮询或重试的步骤记录。
func (s *GORMStore) ListDueSteps(ctx context.Context, tenantID, actionType string, statuses []string, dueBefore time.Time, limit int) ([]StepExecutionRecord, error) {
	limit = normalizeLimit(limit)
	query := s.db.WithContext(ctx).Model(&StepExecutionRecord{}).
		Where("(next_poll_at IS NULL OR next_poll_at <= ?)", dueBefore.UTC())
	if tenantID != "" {
		query = query.Where("bk_tenant_id = ?", tenantID)
	}
	if actionType != "" {
		query = query.Where("action_type = ?", actionType)
	}
	if len(statuses) > 0 {
		query = query.Where("status IN ?", statuses)
	}
	var records []StepExecutionRecord
	err := query.Order("bk_tenant_id ASC, next_poll_at ASC, id ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list due handle steps: %w", err)
	}
	return records, nil
}

// CreateReminder 创建一条待办提醒计划。
func (s *GORMStore) CreateReminder(ctx context.Context, record ReminderRecord) (ReminderRecord, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.Kind); err != nil {
		return ReminderRecord{}, err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	if err := s.db.WithContext(ctx).Create(&record).Error; err != nil {
		return ReminderRecord{}, fmt.Errorf("create handle reminder: %w", err)
	}
	return record, nil
}

// ListDueReminders 列出到期且处于激活态的提醒计划。
func (s *GORMStore) ListDueReminders(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]ReminderRecord, error) {
	limit = normalizeLimit(limit)
	query := s.db.WithContext(ctx).Model(&ReminderRecord{}).
		Where("active = ? AND next_remind_at <= ?", true, dueBefore.UTC())
	if tenantID != "" {
		query = query.Where("bk_tenant_id = ?", tenantID)
	}
	var records []ReminderRecord
	err := query.Order("bk_tenant_id ASC, next_remind_at ASC, id ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list due handle reminders: %w", err)
	}
	return records, nil
}

// ListRemindersByAlert 列出告警的所有提醒记录。
func (s *GORMStore) ListRemindersByAlert(ctx context.Context, tenantID, alertID string) ([]ReminderRecord, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	var records []ReminderRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		Order("id ASC").
		Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list handle reminders by alert: %w", err)
	}
	return records, nil
}

// UpdateReminder 更新提醒激活状态、已提醒次数与下次提醒时间。
func (s *GORMStore) UpdateReminder(ctx context.Context, record ReminderRecord) error {
	if err := requireNonEmpty(record.BKTenantID); err != nil || record.ID == 0 {
		return ErrInvalidInput
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	res := s.db.WithContext(ctx).
		Model(&ReminderRecord{}).
		Where("bk_tenant_id = ? AND id = ?", record.BKTenantID, record.ID).
		Updates(map[string]any{
			"next_remind_at": record.NextRemindAt.UTC(),
			"active":         record.Active,
			"count":          record.Count,
			"payload_json":   record.PayloadJSON,
			"updated_at":     record.UpdatedAt.UTC(),
		})
	if res.Error != nil {
		return fmt.Errorf("update handle reminder: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// CancelRemindersByAlert 停用指定告警下匹配类型的所有提醒。
func (s *GORMStore) CancelRemindersByAlert(ctx context.Context, tenantID, alertID string, kinds []string, updatedAt time.Time) error {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	query := s.db.WithContext(ctx).
		Model(&ReminderRecord{}).
		Where("bk_tenant_id = ? AND alert_id = ? AND active = ?", tenantID, alertID, true)
	if len(kinds) > 0 {
		query = query.Where("kind IN ?", kinds)
	}
	if err := query.Updates(map[string]any{"active": false, "updated_at": updatedAt.UTC()}).Error; err != nil {
		return fmt.Errorf("cancel handle reminders: %w", err)
	}
	return nil
}

// CreateUpgrade 创建超时升级记录。
func (s *GORMStore) CreateUpgrade(ctx context.Context, record UpgradeRecord) (UpgradeRecord, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID); err != nil {
		return UpgradeRecord{}, err
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	if err := s.db.WithContext(ctx).Create(&record).Error; err != nil {
		return UpgradeRecord{}, fmt.Errorf("create handle upgrade: %w", err)
	}
	return record, nil
}

// ListDueUpgrades 列出到期且未触发未取消的超时升级计划。
func (s *GORMStore) ListDueUpgrades(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]UpgradeRecord, error) {
	limit = normalizeLimit(limit)
	query := s.db.WithContext(ctx).Model(&UpgradeRecord{}).
		Where("triggered = ? AND cancelled = ? AND upgrade_at <= ?", false, false, dueBefore.UTC())
	if tenantID != "" {
		query = query.Where("bk_tenant_id = ?", tenantID)
	}
	var records []UpgradeRecord
	err := query.Order("bk_tenant_id ASC, upgrade_at ASC, id ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list due handle upgrades: %w", err)
	}
	return records, nil
}

// ListUpgradesByAlert 列出某告警下的所有超时升级记录。
func (s *GORMStore) ListUpgradesByAlert(ctx context.Context, tenantID, alertID string) ([]UpgradeRecord, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	var records []UpgradeRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		Order("id ASC").
		Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list handle upgrades by alert: %w", err)
	}
	return records, nil
}

// MarkUpgradeTriggered 通过 CAS 更新将超时升级标记为已触发。
func (s *GORMStore) MarkUpgradeTriggered(ctx context.Context, tenantID string, id uint64, updatedAt time.Time) (bool, error) {
	if err := requireNonEmpty(tenantID); err != nil || id == 0 {
		return false, ErrInvalidInput
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res := s.db.WithContext(ctx).
		Model(&UpgradeRecord{}).
		Where("bk_tenant_id = ? AND id = ? AND triggered = ? AND cancelled = ?", tenantID, id, false, false).
		Updates(map[string]any{"triggered": true, "updated_at": updatedAt.UTC()})
	if res.Error != nil {
		return false, fmt.Errorf("mark handle upgrade triggered: %w", res.Error)
	}
	return res.RowsAffected > 0, nil
}

// CancelUpgradesByAlert 取消某告警下所有尚未触发的超时升级计划。
func (s *GORMStore) CancelUpgradesByAlert(ctx context.Context, tenantID, alertID string, updatedAt time.Time) error {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	err := s.db.WithContext(ctx).
		Model(&UpgradeRecord{}).
		Where("bk_tenant_id = ? AND alert_id = ? AND triggered = ? AND cancelled = ?", tenantID, alertID, false, false).
		Updates(map[string]any{"cancelled": true, "updated_at": updatedAt.UTC()}).Error
	if err != nil {
		return fmt.Errorf("cancel handle upgrades: %w", err)
	}
	return nil
}

// EnqueueNotification 按 (bk_tenant_id, delivery_key) 幂等登记通知外发任务。
func (s *GORMStore) EnqueueNotification(ctx context.Context, record NotificationRecord) (NotificationRecord, bool, error) {
	if err := requireNonEmpty(record.BKTenantID, record.AlertID, record.DeliveryKey, record.Channel, record.Recipient); err != nil {
		return NotificationRecord{}, false, err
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
	err := s.db.WithContext(ctx).Create(&record).Error
	if err == nil {
		return record, true, nil
	}
	if isDuplicateKeyError(err) {
		var existing NotificationRecord
		getErr := s.db.WithContext(ctx).
			Where("bk_tenant_id = ? AND delivery_key = ?", record.BKTenantID, record.DeliveryKey).
			First(&existing).Error
		if getErr == nil {
			return existing, false, nil
		}
		return NotificationRecord{}, false, fmt.Errorf("reload existing notification: %w", getErr)
	}
	return NotificationRecord{}, false, fmt.Errorf("enqueue handle notification: %w", err)
}

// ListDueNotifications 列出待发送或已到重试时间的通知。
func (s *GORMStore) ListDueNotifications(ctx context.Context, tenantID string, dueBefore time.Time, limit int) ([]NotificationRecord, error) {
	limit = normalizeLimit(limit)
	query := s.db.WithContext(ctx).Model(&NotificationRecord{}).
		Where(`(status IN ? AND (next_retry_at IS NULL OR next_retry_at <= ?)) OR
			(status IN ? AND next_retry_at <= ?)`, []string{"pending", "failed"}, dueBefore.UTC(), []string{"sent", "exhausted"}, dueBefore.UTC())
	if tenantID != "" {
		query = query.Where("bk_tenant_id = ?", tenantID)
	}
	var records []NotificationRecord
	err := query.Order("bk_tenant_id ASC, id ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list due handle notifications: %w", err)
	}
	return records, nil
}

// ListNotificationsByAlert 查询告警下的全部通知送达审计记录。
func (s *GORMStore) ListNotificationsByAlert(ctx context.Context, tenantID, alertID string) ([]NotificationRecord, error) {
	if err := requireNonEmpty(tenantID, alertID); err != nil {
		return nil, err
	}
	var records []NotificationRecord
	err := s.db.WithContext(ctx).
		Where("bk_tenant_id = ? AND alert_id = ?", tenantID, alertID).
		Order("id ASC").
		Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list handle notifications by alert: %w", err)
	}
	return records, nil
}

// UpdateNotification 更新通知送达状态、重试次数和错误信息。
func (s *GORMStore) UpdateNotification(ctx context.Context, record NotificationRecord) error {
	if err := requireNonEmpty(record.BKTenantID, record.DeliveryKey); err != nil {
		return err
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	res := s.db.WithContext(ctx).
		Model(&NotificationRecord{}).
		Where("bk_tenant_id = ? AND delivery_key = ?", record.BKTenantID, record.DeliveryKey).
		Updates(map[string]any{
			"status":        record.Status,
			"retry_count":   record.RetryCount,
			"max_retries":   record.MaxRetries,
			"last_error":    record.LastError,
			"next_retry_at": record.NextRetryAt,
			"sent_at":       record.SentAt,
			"updated_at":    record.UpdatedAt.UTC(),
		})
	if res.Error != nil {
		return fmt.Errorf("update handle notification: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordReceipt 按 (bk_tenant_id, scope, receipt_key) 原子写入操作或回调去重回执。
func (s *GORMStore) RecordReceipt(ctx context.Context, record OperationReceiptRecord) (OperationReceiptRecord, bool, error) {
	if err := requireNonEmpty(record.BKTenantID, record.Scope, record.ReceiptKey); err != nil {
		return OperationReceiptRecord{}, false, err
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = time.Now().UTC()
	}
	err := s.db.WithContext(ctx).Create(&record).Error
	if err == nil {
		return record, true, nil
	}
	if isDuplicateKeyError(err) {
		var existing OperationReceiptRecord
		getErr := s.db.WithContext(ctx).
			Where("bk_tenant_id = ? AND scope = ? AND receipt_key = ?", record.BKTenantID, record.Scope, record.ReceiptKey).
			First(&existing).Error
		if getErr == nil {
			return existing, false, nil
		}
		return OperationReceiptRecord{}, false, fmt.Errorf("reload existing receipt: %w", getErr)
	}
	return OperationReceiptRecord{}, false, fmt.Errorf("record handle receipt: %w", err)
}

func (s *GORMStore) CompleteReceipt(ctx context.Context, record OperationReceiptRecord, resultJSON string) error {
	return s.db.WithContext(ctx).Model(&OperationReceiptRecord{}).
		Where("id = ? AND bk_tenant_id = ? AND request_digest = ?", record.ID, record.BKTenantID, record.RequestDigest).
		Where("COALESCE(result_json, '') = ?", record.ResultJSON).
		Update("result_json", resultJSON).Error
}

func (s *GORMStore) ListPendingReceipts(ctx context.Context, scope string, afterID uint64, limit int) ([]OperationReceiptRecord, error) {
	var records []OperationReceiptRecord
	err := s.db.WithContext(ctx).
		Where("scope = ? AND id > ? AND request_json IS NOT NULL AND request_json <> '' AND (result_json IS NULL OR result_json = '')", scope, afterID).
		Order("id").Limit(normalizeLimit(limit)).Find(&records).Error
	return records, err
}

func isDuplicateKeyError(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var mysqlErr *mysqldriver.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlErrDuplicateEntry {
		return true
	}
	return false
}

var _ Store = (*GORMStore)(nil)
