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
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func runStoreContractSuite(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	t.Run("owner isolation and idempotency", func(t *testing.T) {
		owner, created, err := s.SetOwnerIfAbsent(ctx, ExecuteOwnerRecord{
			BKTenantID: "t1", AlertID: "a1", Ownership: "linkd", CreatedAt: now, UpdatedAt: now,
		})
		if err != nil || !created || owner.Ownership != "linkd" {
			t.Fatalf("first SetOwnerIfAbsent failed: owner=%+v created=%v err=%v", owner, created, err)
		}
		again, created, err := s.SetOwnerIfAbsent(ctx, ExecuteOwnerRecord{
			BKTenantID: "t1", AlertID: "a1", Ownership: "kac", CreatedAt: now, UpdatedAt: now,
		})
		if err != nil || created || again.Ownership != "linkd" {
			t.Fatalf("second SetOwnerIfAbsent should preserve linkd: owner=%+v created=%v err=%v", again, created, err)
		}
		if _, found, err := s.GetOwner(ctx, "t2", "a1"); err != nil || found {
			t.Fatalf("tenant isolation violated: found=%v err=%v", found, err)
		}
		if err := s.UpsertOwner(ctx, ExecuteOwnerRecord{
			BKTenantID: "t1", AlertID: "a1", Ownership: "dual", UpdatedAt: now.Add(time.Minute),
		}); err != nil {
			t.Fatalf("UpsertOwner failed: %v", err)
		}
		got, found, err := s.GetOwner(ctx, "t1", "a1")
		if err != nil || !found || got.Ownership != "dual" {
			t.Fatalf("unexpected owner after upsert: got=%+v found=%v err=%v", got, found, err)
		}
	})

	t.Run("decision idempotent freeze and concurrent race", func(t *testing.T) {
		var wg sync.WaitGroup
		createdCount := 0
		var mu sync.Mutex
		for i := range 8 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				rec := ExecuteDecisionRecord{
					BKTenantID:     "t1",
					AlertID:        "a-freeze",
					ActionID:       "act-freeze-1",
					ExecuteKey:     "exec-key-1",
					Matched:        true,
					PolicyID:       "pol-1",
					PolicyVersion:  int64(idx + 1),
					RuleID:         "r-1",
					Priority:       10,
					Action:         "dispatch",
					FrozenPlanJSON: `{"action":"dispatch"}`,
					Status:         "frozen",
					CreatedAt:      now,
					UpdatedAt:      now,
				}
				_, created, err := s.FreezeDecision(ctx, rec)
				if err != nil {
					t.Errorf("FreezeDecision error: %v", err)
					return
				}
				if created {
					mu.Lock()
					createdCount++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		if createdCount != 1 {
			t.Fatalf("expected exactly 1 created decision, got %d", createdCount)
		}

		// 不同租户同 action_id 允许独立冻结
		_, createdT2, err := s.FreezeDecision(ctx, ExecuteDecisionRecord{
			BKTenantID:     "t2",
			AlertID:        "a-freeze",
			ActionID:       "act-freeze-1",
			ExecuteKey:     "exec-key-2",
			Matched:        true,
			PolicyID:       "pol-2",
			PolicyVersion:  1,
			RuleID:         "r-2",
			Priority:       20,
			Action:         "auto_close",
			FrozenPlanJSON: `{"action":"auto_close"}`,
			Status:         "frozen",
			CreatedAt:      now,
			UpdatedAt:      now,
		})
		if err != nil || !createdT2 {
			t.Fatalf("tenant t2 freeze failed: created=%v err=%v", createdT2, err)
		}

		if err := s.UpdateDecisionStatus(ctx, "t1", "act-freeze-1", "completed", now.Add(time.Minute)); err != nil {
			t.Fatalf("UpdateDecisionStatus failed: %v", err)
		}
		dec, found, err := s.GetDecision(ctx, "t1", "act-freeze-1")
		if err != nil || !found || dec.Status != "completed" {
			t.Fatalf("unexpected decision: %+v found=%v err=%v", dec, found, err)
		}
		latest, found, err := s.GetLatestDecisionByAlert(ctx, "t1", "a-freeze")
		if err != nil || !found || latest.ActionID != "act-freeze-1" {
			t.Fatalf("unexpected latest decision: %+v found=%v err=%v", latest, found, err)
		}
	})

	t.Run("step executions lifecycle and due polling", func(t *testing.T) {
		pollAt := now.Add(30 * time.Second)
		step, created, err := s.CreateStepExecution(ctx, StepExecutionRecord{
			BKTenantID:       "t1",
			AlertID:          "a-step",
			ActionID:         "act-step",
			StepID:           "step-1",
			OperationID:      "op-step-1",
			ActionType:       "create_ticket",
			PluginName:       "ticket",
			PluginVersion:    "1.0.0",
			ExternalProvider: "itsm",
			ExternalID:       "INC-1001",
			Status:           "running",
			CloseOnFinish:    true,
			ParamsJSON:       `{}`,
			ResultJSON:       `{}`,
			NextPollAt:       &pollAt,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
		if err != nil || !created {
			t.Fatalf("CreateStepExecution failed: step=%+v created=%v err=%v", step, created, err)
		}
		_, createdAgain, err := s.CreateStepExecution(ctx, step)
		if err != nil || createdAgain {
			t.Fatalf("duplicate step should be idempotent: created=%v err=%v", createdAgain, err)
		}

		byExt, found, err := s.GetStepExecutionByExternal(ctx, "t1", "itsm", "INC-1001")
		if err != nil || !found || byExt.StepID != "step-1" {
			t.Fatalf("GetStepExecutionByExternal failed: %+v found=%v err=%v", byExt, found, err)
		}
		if _, found, err := s.GetStepExecutionByExternal(ctx, "t2", "itsm", "INC-1001"); err != nil || found {
			t.Fatalf("tenant isolation failed on external lookup")
		}
		byOp, found, err := s.GetStepExecutionByOperation(ctx, "t1", "op-step-1")
		if err != nil || !found || byOp.StepID != "step-1" {
			t.Fatalf("GetStepExecutionByOperation failed: %+v found=%v err=%v", byOp, found, err)
		}

		dueEarly, err := s.ListDueSteps(ctx, "t1", "create_ticket", []string{"running"}, now, 10)
		if err != nil || len(dueEarly) != 0 {
			t.Fatalf("expected 0 due steps before pollAt, got %d err=%v", len(dueEarly), err)
		}
		dueNow, err := s.ListDueSteps(ctx, "t1", "create_ticket", []string{"running"}, pollAt, 10)
		if err != nil || len(dueNow) != 1 {
			t.Fatalf("expected 1 due step at pollAt, got %d err=%v", len(dueNow), err)
		}

		pending := `{"status":"succeeded","at":"2026-12-09T10:00:30Z"}`
		step.PendingOutcome = &pending
		if err := s.UpdateStepExecution(ctx, step); err != nil {
			t.Fatal(err)
		}
		persisted, found, err := s.GetStepExecution(ctx, "t1", "step-1")
		if err != nil || !found || persisted.PendingOutcome == nil || *persisted.PendingOutcome != pending {
			t.Fatalf("pending outcome not persisted: %+v, %v", persisted, err)
		}
		step.Status = "succeeded"
		step.PendingOutcome = nil
		step.NextPollAt = nil
		step.UpdatedAt = pollAt.Add(time.Second)
		if err := s.UpdateStepExecution(ctx, step); err != nil {
			t.Fatalf("UpdateStepExecution failed: %v", err)
		}
		steps, err := s.ListStepsByAlert(ctx, "t1", "a-step")
		if err != nil || len(steps) != 1 || steps[0].Status != "succeeded" || steps[0].PendingOutcome != nil {
			t.Fatalf("ListStepsByAlert unexpected: %+v err=%v", steps, err)
		}
	})

	t.Run("reminders due scan and selective cancel", func(t *testing.T) {
		r1, err := s.CreateReminder(ctx, ReminderRecord{
			BKTenantID:      "t1",
			AlertID:         "a-rem",
			Kind:            "not_response",
			IntervalMinutes: 15,
			NextRemindAt:    now.Add(15 * time.Minute),
			Active:          true,
			PayloadJSON:     `{}`,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
		if err != nil {
			t.Fatalf("CreateReminder r1: %v", err)
		}
		r2, err := s.CreateReminder(ctx, ReminderRecord{
			BKTenantID:      "t1",
			AlertID:         "a-rem",
			Kind:            "not_close",
			IntervalMinutes: 60,
			NextRemindAt:    now.Add(60 * time.Minute),
			Active:          true,
			PayloadJSON:     `{}`,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
		if err != nil {
			t.Fatalf("CreateReminder r2: %v", err)
		}
		due, err := s.ListDueReminders(ctx, "t1", now.Add(20*time.Minute), 10)
		if err != nil || len(due) != 1 || due[0].ID != r1.ID {
			t.Fatalf("unexpected due reminders: %+v err=%v", due, err)
		}
		if err := s.CancelRemindersByAlert(ctx, "t1", "a-rem", []string{"not_response"}, now.Add(21*time.Minute)); err != nil {
			t.Fatalf("CancelRemindersByAlert: %v", err)
		}
		dueAfter, err := s.ListDueReminders(ctx, "t1", now.Add(70*time.Minute), 10)
		if err != nil || len(dueAfter) != 1 || dueAfter[0].ID != r2.ID {
			t.Fatalf("expected only not_close remaining, got %+v err=%v", dueAfter, err)
		}
	})

	t.Run("upgrades CAS trigger and cancel", func(t *testing.T) {
		u1, err := s.CreateUpgrade(ctx, UpgradeRecord{
			BKTenantID:          "t1",
			AlertID:             "a-upg",
			AfterMinutes:        30,
			UpgradeAt:           now.Add(30 * time.Minute),
			TargetAssigneesJSON: `{"groups":["ops-lead"]}`,
			CreatedAt:           now,
			UpdatedAt:           now,
		})
		if err != nil {
			t.Fatalf("CreateUpgrade: %v", err)
		}
		due, err := s.ListDueUpgrades(ctx, "t1", now.Add(35*time.Minute), 10)
		if err != nil || len(due) != 1 || due[0].ID != u1.ID {
			t.Fatalf("ListDueUpgrades unexpected: %+v err=%v", due, err)
		}
		ok1, err := s.MarkUpgradeTriggered(ctx, "t1", u1.ID, now.Add(35*time.Minute))
		if err != nil || !ok1 {
			t.Fatalf("first MarkUpgradeTriggered failed: ok=%v err=%v", ok1, err)
		}
		ok2, err := s.MarkUpgradeTriggered(ctx, "t1", u1.ID, now.Add(36*time.Minute))
		if err != nil || ok2 {
			t.Fatalf("second MarkUpgradeTriggered must fail CAS: ok=%v err=%v", ok2, err)
		}
	})

	t.Run("notifications idempotent enqueue and retry", func(t *testing.T) {
		n1, created, err := s.EnqueueNotification(ctx, NotificationRecord{
			BKTenantID:  "t1",
			AlertID:     "a-not",
			DeliveryKey: "dk-1",
			Scene:       "dispatch",
			Round:       1,
			Channel:     "wecom",
			Recipient:   "alice",
			PayloadJSON: `{}`,
			Status:      "pending",
			MaxRetries:  3,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		if err != nil || !created {
			t.Fatalf("EnqueueNotification: %+v created=%v err=%v", n1, created, err)
		}
		_, createdDup, err := s.EnqueueNotification(ctx, n1)
		if err != nil || createdDup {
			t.Fatalf("duplicate notification should be deduplicated: created=%v err=%v", createdDup, err)
		}
		due, err := s.ListDueNotifications(ctx, "t1", now, 10)
		if err != nil || len(due) != 1 {
			t.Fatalf("ListDueNotifications unexpected: %+v err=%v", due, err)
		}
		sentAt := now.Add(time.Second)
		n1.Status = "sent"
		n1.SentAt = &sentAt
		n1.UpdatedAt = sentAt
		if err := s.UpdateNotification(ctx, n1); err != nil {
			t.Fatalf("UpdateNotification: %v", err)
		}
		dueAfter, err := s.ListDueNotifications(ctx, "t1", now.Add(time.Minute), 10)
		if err != nil || len(dueAfter) != 0 {
			t.Fatalf("expected 0 due notifications after sent, got %d err=%v", len(dueAfter), err)
		}
	})

	t.Run("operation receipts dedup", func(t *testing.T) {
		createdAt := now.Add(123456789 * time.Nanosecond).Truncate(time.Millisecond)
		r1, created, err := s.RecordReceipt(ctx, OperationReceiptRecord{
			BKTenantID: "t1", Scope: "manual_op", ReceiptKey: "a1:op1", RequestDigest: "digest-a", CreatedAt: createdAt,
		})
		if err != nil || !created || r1.RequestDigest != "digest-a" {
			t.Fatalf("RecordReceipt first failed: %+v created=%v err=%v", r1, created, err)
		}
		r2, created, err := s.RecordReceipt(ctx, OperationReceiptRecord{
			BKTenantID: "t1", Scope: "manual_op", ReceiptKey: "a1:op1", RequestDigest: "digest-b", CreatedAt: now,
		})
		if err != nil || created || r2.RequestDigest != "digest-a" || !r2.CreatedAt.Equal(r1.CreatedAt) {
			t.Fatalf("RecordReceipt duplicate should return original digest: %+v created=%v err=%v", r2, created, err)
		}
	})
}

func TestMemoryStoreContract(t *testing.T) {
	runStoreContractSuite(t, NewMemoryStore())
}

func TestGORMModelTableNamesAndDryRunSQL(t *testing.T) {
	expectedTables := map[string]string{
		"owners":        (ExecuteOwnerRecord{}).TableName(),
		"decisions":     (ExecuteDecisionRecord{}).TableName(),
		"steps":         (StepExecutionRecord{}).TableName(),
		"reminders":     (ReminderRecord{}).TableName(),
		"upgrades":      (UpgradeRecord{}).TableName(),
		"notifications": (NotificationRecord{}).TableName(),
		"receipts":      (OperationReceiptRecord{}).TableName(),
	}
	want := map[string]string{
		"owners":        "handle_execute_owners",
		"decisions":     "handle_execute_decisions",
		"steps":         "handle_step_executions",
		"reminders":     "handle_reminders",
		"upgrades":      "handle_upgrades",
		"notifications": "handle_notifications",
		"receipts":      "handle_operation_receipts",
	}
	for k, w := range want {
		if expectedTables[k] != w {
			t.Fatalf("table %s mismatch: got %q want %q", k, expectedTables[k], w)
		}
	}
	if len(AllModels()) != 7 {
		t.Fatalf("expected 7 GORM models, got %d", len(AllModels()))
	}

	if _, err := NewGORMStore(nil); err == nil {
		t.Fatalf("expected error for nil gorm.DB")
	}
	if _, err := OpenMySQL(context.Background(), "", MySQLOptions{}); err == nil {
		t.Fatalf("expected error for empty mysql dsn")
	}
	if !isDuplicateKeyError(&mysqldriver.MySQLError{Number: mysqlErrDuplicateEntry}) {
		t.Fatalf("expected MySQL 1062 to be recognized as duplicate key error")
	}
	if !isDuplicateKeyError(gorm.ErrDuplicatedKey) {
		t.Fatalf("expected gorm.ErrDuplicatedKey to be recognized")
	}

	// 使用 DryRun 验证 GORM MySQL 方言 SQL 构造与租户过滤条件（禁止触发真实网络连接）
	dryDB, err := gorm.Open(gormmysql.New(gormmysql.Config{
		DSN:                       "user:pass@tcp(127.0.0.1:3306)/linkd_dryrun",
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open dryrun gorm db: %v", err)
	}
	stmt := dryDB.Session(&gorm.Session{DryRun: true}).
		Where("bk_tenant_id = ? AND action_id = ?", "t1", "act-1").
		First(&ExecuteDecisionRecord{}).Statement
	sqlText := stmt.SQL.String()
	if !strings.Contains(sqlText, "`handle_execute_decisions`") || !strings.Contains(sqlText, "bk_tenant_id = ?") {
		t.Fatalf("unexpected generated SQL: %s", sqlText)
	}
}

// TestGORMStoreMySQLIntegration 在配置 LINKD_HANDLE_MYSQL_DSN 环境变量时对真实 MySQL 执行完整契约测试。
func TestGORMStoreMySQLIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("LINKD_HANDLE_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("LINKD_HANDLE_MYSQL_DSN not set; skipping real MySQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, err := OpenMySQL(ctx, dsn, MySQLOptions{})
	if err != nil {
		t.Fatalf("OpenMySQL failed: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 清理测试表数据以保证重复执行稳定
	for _, model := range AllModels() {
		if err := store.DB().WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(model).Error; err != nil {
			t.Fatalf("cleanup model %T: %v", model, err)
		}
	}

	runStoreContractSuite(t, store)
}
