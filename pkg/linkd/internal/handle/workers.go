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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"linkd/internal/config"
	"linkd/internal/handle/storage"
)

const defaultWorkerBatchSize = 64

// Worker 抽象五类异步后台任务，同时支持确定性单轮 RunOnce 与周期常驻 Run。
type Worker interface {
	Name() string
	RunOnce(ctx context.Context, now time.Time) (int, error)
	Run(ctx context.Context) error
}

func runPeriodic(ctx context.Context, interval time.Duration, now func() time.Time, step func(context.Context, time.Time) (int, error)) error {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_, _ = step(ctx, now())
		}
	}
}

// UpgradeWorker 周期领取到期的超时升级计划，在告警租约内重检状态并推进升级分派与通知。
type UpgradeWorker struct {
	orch      *Orchestrator
	tenantID  string
	interval  time.Duration
	batchSize int
}

// NewUpgradeWorker 创建超时升级后台 Worker。
func NewUpgradeWorker(orch *Orchestrator, interval time.Duration, batchSize int) *UpgradeWorker {
	if batchSize <= 0 {
		batchSize = defaultWorkerBatchSize
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &UpgradeWorker{orch: orch, interval: interval, batchSize: batchSize}
}

// Name 返回 Worker 名称。
func (w *UpgradeWorker) Name() string { return "upgrade_worker" }

// Run 周期运行超时升级巡检直至 ctx 取消。
func (w *UpgradeWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, w.interval, w.orch.now, w.RunOnce)
}

// RunOnce 确定性执行单轮超时升级推进，返回本轮处理的记录数。
func (w *UpgradeWorker) RunOnce(ctx context.Context, now time.Time) (int, error) {
	upgrades, err := w.orch.store.ListDueUpgrades(ctx, w.tenantID, now, w.batchSize)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, item := range upgrades {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if err := w.processUpgrade(ctx, item, now); err != nil {
			if errors.Is(err, ErrLeaseBusy) {
				continue
			}
			w.orch.logger.Warn("process upgrade failed",
				"module", "handle",
				"operation", "upgrade_worker",
				"bk_tenant_id", item.BKTenantID,
				"alert_id", item.AlertID,
				"error", err,
			)
			continue
		}
		processed++
	}
	return processed, nil
}

func (w *UpgradeWorker) processUpgrade(ctx context.Context, item storage.UpgradeRecord, now time.Time) error {
	lease, err := w.orch.leases.Acquire(ctx, item.BKTenantID, item.AlertID, w.orch.leaseTTL)
	if err != nil {
		return err
	}
	defer func() { _ = w.orch.leases.Release(context.WithoutCancel(ctx), lease) }()

	alert, err := w.orch.alerts.GetAlertView(ctx, item.BKTenantID, item.AlertID)
	if err != nil {
		return err
	}
	// 告警若已响应、已手动处理或已终结，撤销升级计划而非继续升级。
	if alert.IsLifecycleTerminal() || alert.Disposal == nil || alert.Disposal.Status != DisposalStatusWaiting {
		return w.orch.store.CancelUpgradesByAlert(ctx, item.BKTenantID, item.AlertID, now)
	}

	ok, err := w.orch.store.MarkUpgradeTriggered(ctx, item.BKTenantID, item.ID, now)
	if err != nil || !ok {
		return err
	}

	var selector AssigneeSelector
	_ = json.Unmarshal([]byte(item.TargetAssigneesJSON), &selector)
	extraAssignees, err := w.orch.assignees.ResolveAssignees(ctx, item.BKTenantID, item.AlertID, selector, now)
	if err != nil {
		return err
	}

	updated := *alert.Disposal
	updated.Assignees = mergeUniqueStrings(updated.Assignees, extraAssignees)
	updated.UpdatedAt = now
	updated.Summary = fmt.Sprintf("upgraded after %d minutes", item.AfterMinutes)
	if err := w.orch.updater.UpdateAlertDisposal(ctx, item.BKTenantID, item.AlertID, updated); err != nil {
		return err
	}

	rule, ruleErr := w.orch.loadFrozenRuleLocked(ctx, item.BKTenantID, item.ActionID)
	var notifyPlan NotifyPlan
	if ruleErr == nil {
		notifyPlan = rule.Notify
	}
	if len(notifyPlan.Methods) == 0 && len(notifyPlan.Robots) == 0 {
		notifyPlan.Methods = []string{"wecom"}
	}
	targets := extraAssignees
	if len(targets) == 0 {
		targets = updated.Assignees
	}
	w.orch.enqueueAndMaybeSend(ctx, item.BKTenantID, item.AlertID, item.ActionID, "upgrade", 1, notifyPlan, targets, alert, updated.Summary)
	return nil
}

// ReminderWorker 周期执行延迟首发通知、未响应提醒与未关闭提醒。
type ReminderWorker struct {
	orch      *Orchestrator
	tenantID  string
	interval  time.Duration
	batchSize int
}

// NewReminderWorker 创建提醒后台 Worker。
func NewReminderWorker(orch *Orchestrator, interval time.Duration, batchSize int) *ReminderWorker {
	if batchSize <= 0 {
		batchSize = defaultWorkerBatchSize
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &ReminderWorker{orch: orch, interval: interval, batchSize: batchSize}
}

// Name 返回 Worker 名称。
func (w *ReminderWorker) Name() string { return "reminder_worker" }

// Run 周期运行提醒巡检直至 ctx 取消。
func (w *ReminderWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, w.interval, w.orch.now, w.RunOnce)
}

// RunOnce 确定性执行单轮到期提醒。
func (w *ReminderWorker) RunOnce(ctx context.Context, now time.Time) (int, error) {
	reminders, err := w.orch.store.ListDueReminders(ctx, w.tenantID, now, w.batchSize)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, item := range reminders {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if err := w.processReminder(ctx, item, now); err != nil {
			if errors.Is(err, ErrLeaseBusy) {
				continue
			}
			w.orch.logger.Warn("process reminder failed",
				"module", "handle",
				"operation", "reminder_worker",
				"bk_tenant_id", item.BKTenantID,
				"alert_id", item.AlertID,
				"error", err,
			)
			continue
		}
		processed++
	}
	return processed, nil
}

func (w *ReminderWorker) processReminder(ctx context.Context, item storage.ReminderRecord, now time.Time) error {
	lease, err := w.orch.leases.Acquire(ctx, item.BKTenantID, item.AlertID, w.orch.leaseTTL)
	if err != nil {
		return err
	}
	defer func() { _ = w.orch.leases.Release(context.WithoutCancel(ctx), lease) }()

	alert, err := w.orch.alerts.GetAlertView(ctx, item.BKTenantID, item.AlertID)
	if err != nil {
		return err
	}

	// 告警终结时停用全部提醒。
	if alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal()) {
		item.Active = false
		item.UpdatedAt = now
		return w.orch.store.UpdateReminder(ctx, item)
	}

	// 未响应提醒仅在 waiting 状态生效。
	if item.Kind == ReminderKindNotResponse && (alert.Disposal == nil || alert.Disposal.Status != DisposalStatusWaiting) {
		item.Active = false
		item.UpdatedAt = now
		return w.orch.store.UpdateReminder(ctx, item)
	}

	var payload reminderPayload
	_ = json.Unmarshal([]byte(item.PayloadJSON), &payload)
	recipients := payload.Assignees
	if alert.Disposal != nil && len(alert.Disposal.Assignees) > 0 {
		recipients = alert.Disposal.Assignees
	}

	item.Count++
	scene := "dispatch"
	switch item.Kind {
	case ReminderKindDelayInitial:
		scene = "dispatch"
		item.Active = false
	case ReminderKindNotResponse:
		scene = "not_response_remind"
		item.NextRemindAt = now.Add(time.Duration(max(item.IntervalMinutes, 1)) * time.Minute)
	case ReminderKindNotClose:
		scene = "not_close_remind"
		item.NextRemindAt = now.Add(time.Duration(max(item.IntervalMinutes, 1)) * time.Minute)
	default:
		item.Active = false
	}
	item.UpdatedAt = now
	if err := w.orch.store.UpdateReminder(ctx, item); err != nil {
		return err
	}

	w.orch.enqueueAndMaybeSend(ctx, item.BKTenantID, item.AlertID, item.ActionID, scene, item.Count, payload.Notify, recipients, alert, payload.Remark)
	return nil
}

// HealingWorker 按冻结插件版本推进自愈重试与外部任务状态查询结算。
type HealingWorker struct {
	orch      *Orchestrator
	tenantID  string
	interval  time.Duration
	batchSize int
}

// NewHealingWorker 创建自愈后台轮询与重试 Worker。
func NewHealingWorker(orch *Orchestrator, interval time.Duration, batchSize int) *HealingWorker {
	if batchSize <= 0 {
		batchSize = defaultWorkerBatchSize
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &HealingWorker{orch: orch, interval: interval, batchSize: batchSize}
}

// Name 返回 Worker 名称。
func (w *HealingWorker) Name() string { return "healing_worker" }

// Run 周期运行自愈推进直至 ctx 取消。
func (w *HealingWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, w.interval, w.orch.now, w.RunOnce)
}

// RunOnce 确定性执行单轮自愈重试或状态轮询。
func (w *HealingWorker) RunOnce(ctx context.Context, now time.Time) (int, error) {
	steps, err := w.orch.store.ListDueSteps(
		ctx,
		w.tenantID,
		string(ActionAutoHeal),
		[]string{StepStatusApproved, StepStatusStarting, StepStatusRunning, StepStatusUnknown},
		now,
		w.batchSize,
	)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, step := range steps {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if err := w.processHealStep(ctx, step, now); err != nil {
			if errors.Is(err, ErrLeaseBusy) {
				continue
			}
			w.orch.logger.Warn("process heal step failed",
				"module", "handle",
				"operation", "healing_worker",
				"bk_tenant_id", step.BKTenantID,
				"alert_id", step.AlertID,
				"step_id", step.StepID,
				"error", err,
			)
			continue
		}
		processed++
	}
	return processed, nil
}

func (w *HealingWorker) processHealStep(ctx context.Context, step storage.StepExecutionRecord, now time.Time) error {
	lease, err := w.orch.leases.Acquire(ctx, step.BKTenantID, step.AlertID, w.orch.leaseTTL)
	if err != nil {
		return err
	}
	defer func() { _ = w.orch.leases.Release(context.WithoutCancel(ctx), lease) }()

	fresh, found, err := w.orch.store.GetStepExecution(ctx, step.BKTenantID, step.StepID)
	if err != nil || !found {
		return err
	}
	if fresh.Status != step.Status || fresh.RetryCount != step.RetryCount ||
		(fresh.NextPollAt != nil && fresh.NextPollAt.After(now)) {
		return nil
	}
	switch fresh.Status {
	case StepStatusApproved, StepStatusStarting, StepStatusRunning, StepStatusUnknown:
	default:
		return nil
	}
	alert, err := w.orch.alerts.GetAlertView(ctx, fresh.BKTenantID, fresh.AlertID)
	if err != nil {
		return err
	}
	if fresh.PendingOutcome != nil || fresh.HealCompletionAt != nil {
		rule, err := w.orch.loadFrozenRuleLocked(ctx, fresh.BKTenantID, fresh.ActionID)
		if err != nil {
			return err
		}
		_, err = w.orch.settleStepLocked(ctx, fresh, "succeeded", nil, "", alert, &rule)
		return err
	}
	terminal := alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal())
	if terminal && fresh.Status == StepStatusApproved {
		fresh.Status = StepStatusCancelled
		fresh.NextPollAt = nil
		fresh.UpdatedAt = now
		return w.orch.store.UpdateStepExecution(ctx, fresh)
	}
	rule, err := w.orch.loadFrozenRuleLocked(ctx, fresh.BKTenantID, fresh.ActionID)
	if err != nil {
		return err
	}

	// 待启动/待重试状态：重新调用 start_heal。
	if fresh.Status == StepStatusApproved {
		_, err := w.orch.startHealStepLocked(ctx, fresh, rule, alert)
		return err
	}

	if w.orch.executor == nil {
		return fmt.Errorf("action executor is not configured")
	}

	resp, execErr := w.orch.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:    fresh.BKTenantID,
		AlertID:       fresh.AlertID,
		ActionID:      fresh.ActionID,
		StepID:        fresh.StepID,
		OperationID:   healAttemptOperationID(fresh),
		PluginName:    fresh.PluginName,
		PluginVersion: fresh.PluginVersion,
		Capability:    CapabilityQueryHeal,
		QueryOnly:     terminal,
		HealFlowID:    rule.HealFlowID,
		ExternalID:    fresh.ExternalID,
		AlertContext:  buildAlertContext(alert),
	})
	if execErr == nil && resp.AnalysisResult["start_unreceived"] == true && fresh.ExternalID == "" {
		if terminal {
			fresh.Status, fresh.NextPollAt, fresh.UpdatedAt = StepStatusCancelled, nil, now
			return w.orch.store.UpdateStepExecution(ctx, fresh)
		}
		_, err := w.orch.startHealStepLocked(ctx, fresh, rule, alert)
		return err
	}
	if execErr != nil || resp.Outcome == OutcomeUnknown {
		nextPoll := now.Add(w.orch.healPollInterval)
		fresh.NextPollAt = &nextPoll
		fresh.UpdatedAt = now
		return w.orch.store.UpdateStepExecution(ctx, fresh)
	}

	status := ""
	if resp.ExternalRef != nil {
		if resp.ExternalRef.ExternalID != "" {
			fresh.ExternalID = resp.ExternalRef.ExternalID
		}
		if resp.ExternalRef.Provider != "" {
			fresh.ExternalProvider = resp.ExternalRef.Provider
		}
		status = resp.ExternalRef.Status
	}
	if status == "" {
		switch resp.Outcome {
		case OutcomeSucceeded:
			status = "succeeded"
		case OutcomeRejected:
			status = "failed"
		default:
			status = "running"
		}
	}
	if fresh.ExternalID != "" && resp.ExternalRef != nil {
		if resp.ExternalRef.ExternalURL != "" {
			fresh.ExternalURL = resp.ExternalRef.ExternalURL
		}
		if !terminal {
			if _, err := w.orch.publishRunningHeal(ctx, fresh, rule, alert, now); err != nil {
				return err
			}
		}
	}
	_, err = w.orch.settleStepLocked(ctx, fresh, status, resp.AnalysisResult, resp.Reason, alert, &rule)
	return err
}

// TicketPollingWorker 按冻结插件版本轮询外部工单状态，并在建单结果未知时按 operation_id 核查防重。
type TicketPollingWorker struct {
	orch      *Orchestrator
	tenantID  string
	interval  time.Duration
	batchSize int
}

// NewTicketPollingWorker 创建工单轮询后台 Worker。
func NewTicketPollingWorker(orch *Orchestrator, interval time.Duration, batchSize int) *TicketPollingWorker {
	if batchSize <= 0 {
		batchSize = defaultWorkerBatchSize
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &TicketPollingWorker{orch: orch, interval: interval, batchSize: batchSize}
}

// Name 返回 Worker 名称。
func (w *TicketPollingWorker) Name() string { return "ticket_polling_worker" }

// Run 周期运行工单状态轮询直至 ctx 取消。
func (w *TicketPollingWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, w.interval, w.orch.now, w.RunOnce)
}

// RunOnce 确定性执行单轮工单查态与结算。
func (w *TicketPollingWorker) RunOnce(ctx context.Context, now time.Time) (int, error) {
	steps, err := w.orch.store.ListDueSteps(
		ctx,
		w.tenantID,
		string(ActionCreateTicket),
		[]string{StepStatusCreating, StepStatusRunning, StepStatusUnknown},
		now,
		w.batchSize,
	)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, step := range steps {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if err := w.processTicketStep(ctx, step, now); err != nil {
			if errors.Is(err, ErrLeaseBusy) {
				continue
			}
			w.orch.logger.Warn("process ticket poll failed",
				"module", "handle",
				"operation", "ticket_polling_worker",
				"bk_tenant_id", step.BKTenantID,
				"alert_id", step.AlertID,
				"step_id", step.StepID,
				"error", err,
			)
			continue
		}
		processed++
	}
	return processed, nil
}

func (w *TicketPollingWorker) processTicketStep(ctx context.Context, step storage.StepExecutionRecord, now time.Time) error {
	if w.orch.executor == nil {
		return fmt.Errorf("action executor is not configured")
	}
	lease, err := w.orch.leases.Acquire(ctx, step.BKTenantID, step.AlertID, w.orch.leaseTTL)
	if err != nil {
		return err
	}
	defer func() { _ = w.orch.leases.Release(context.WithoutCancel(ctx), lease) }()

	fresh, found, err := w.orch.store.GetStepExecution(ctx, step.BKTenantID, step.StepID)
	if err != nil || !found {
		return err
	}
	if fresh.Status != step.Status || fresh.RetryCount != step.RetryCount ||
		(fresh.NextPollAt != nil && fresh.NextPollAt.After(now)) {
		return nil
	}
	switch fresh.Status {
	case StepStatusCreating, StepStatusRunning, StepStatusUnknown:
	default:
		return nil
	}
	alert, err := w.orch.alerts.GetAlertView(ctx, fresh.BKTenantID, fresh.AlertID)
	if err != nil {
		return err
	}
	rule, err := w.orch.loadFrozenRuleLocked(ctx, fresh.BKTenantID, fresh.ActionID)
	if err != nil {
		return err
	}
	if fresh.PendingOutcome != nil || fresh.TicketCompletionAt != nil {
		_, err := w.orch.settleStepLocked(ctx, fresh, "succeeded", nil, "", alert, &rule)
		return err
	}
	terminal := alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal())

	capability := CapabilityQueryTicket
	if strings.TrimSpace(fresh.ExternalID) == "" {
		// 建单超时结果未知时仅按 operation_id 核查原单，绝不重发 create_ticket。
		capability = CapabilityLookupTicket
	}
	resp, execErr := w.orch.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:     fresh.BKTenantID,
		AlertID:        fresh.AlertID,
		ActionID:       fresh.ActionID,
		StepID:         fresh.StepID,
		OperationID:    fresh.OperationID,
		PluginName:     fresh.PluginName,
		PluginVersion:  fresh.PluginVersion,
		Capability:     capability,
		TicketSystemID: rule.TicketSystemID,
		TicketFlowID:   rule.TicketFlowID,
		ExternalID:     fresh.ExternalID,
		AlertContext:   buildAlertContext(alert),
	})
	if execErr == nil && capability == CapabilityLookupTicket && resp.AnalysisResult["create_unreceived"] == true {
		if terminal {
			fresh.Status, fresh.NextPollAt, fresh.UpdatedAt = StepStatusCancelled, nil, now
			return w.orch.store.UpdateStepExecution(ctx, fresh)
		}
		_, err := w.orch.createTicketFromIntent(ctx, fresh, rule, alert)
		return err
	}
	if execErr != nil || resp.Outcome == OutcomeUnknown {
		nextPoll := now.Add(w.orch.ticketPollInterval)
		fresh.NextPollAt = &nextPoll
		fresh.UpdatedAt = now
		return w.orch.store.UpdateStepExecution(ctx, fresh)
	}

	status := ""
	if resp.ExternalRef != nil {
		if resp.ExternalRef.ExternalID != "" {
			fresh.ExternalID = resp.ExternalRef.ExternalID
		}
		if resp.ExternalRef.ExternalURL != "" {
			fresh.ExternalURL = resp.ExternalRef.ExternalURL
		}
		if resp.ExternalRef.Provider != "" {
			fresh.ExternalProvider = resp.ExternalRef.Provider
		}
		status = resp.ExternalRef.Status
	}
	if status == "" {
		switch resp.Outcome {
		case OutcomeSucceeded:
			status = "succeeded"
		case OutcomeRejected:
			status = "failed"
		default:
			status = "running"
		}
	}

	if fresh.ExternalID != "" && !terminal {
		if _, err := w.orch.publishRunningTicket(ctx, fresh, rule, alert, now); err != nil {
			return err
		}
	}

	_, err = w.orch.settleStepLocked(ctx, fresh, status, resp.AnalysisResult, resp.Reason, alert, &rule)
	return err
}

// NotifyWorker 并发外发待发送通知，并仅对局部失败收件人执行退避重试。
type NotifyWorker struct {
	orch        *Orchestrator
	tenantID    string
	interval    time.Duration
	concurrency int
	batchSize   int
}

// NewNotifyWorker 创建通知外发与局部重试 Worker。
func NewNotifyWorker(orch *Orchestrator, interval time.Duration, concurrency, batchSize int) *NotifyWorker {
	if concurrency <= 0 {
		concurrency = 32
	}
	if batchSize <= 0 {
		batchSize = defaultWorkerBatchSize
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &NotifyWorker{orch: orch, interval: interval, concurrency: concurrency, batchSize: batchSize}
}

// Name 返回 Worker 名称。
func (w *NotifyWorker) Name() string { return "notify_worker" }

// Run 周期运行通知外发与重试直至 ctx 取消。
func (w *NotifyWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, w.interval, w.orch.now, w.RunOnce)
}

// RunOnce 确定性执行单轮待发/待重试通知外发。
func (w *NotifyWorker) RunOnce(ctx context.Context, now time.Time) (int, error) {
	if w.orch.notifier == nil {
		return 0, nil
	}
	records, err := w.orch.store.ListDueNotifications(ctx, w.tenantID, now, w.batchSize)
	if err != nil {
		return 0, err
	}
	if len(records) == 0 {
		return 0, nil
	}

	sem := make(chan struct{}, w.concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	processed := 0

	for _, rec := range records {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(r storage.NotificationRecord) {
			defer wg.Done()
			defer func() { <-sem }()
			var msg NotifyMessage
			if err := json.Unmarshal([]byte(r.PayloadJSON), &msg); err != nil {
				msg = NotifyMessage{
					BKTenantID:  r.BKTenantID,
					AlertID:     r.AlertID,
					ActionID:    r.ActionID,
					DeliveryKey: r.DeliveryKey,
					Scene:       r.Scene,
					Round:       r.Round,
					Channel:     r.Channel,
					Recipient:   r.Recipient,
				}
			}
			if r.Status == NotificationStatusPending || r.Status == NotificationStatusFailed {
				if err := w.orch.updateNotificationDelivery(ctx, &r, msg, now); err != nil {
					w.orch.logger.WarnContext(ctx, "save notification delivery failed", "error", err, "delivery_key", msg.DeliveryKey)
					return
				}
			}
			if msg.Metadata["log_id"] != "" {
				if err := w.orch.publishNotificationRollup(ctx, msg, now); err != nil {
					w.orch.logger.WarnContext(ctx, "publish disposition notification status failed", "error", err, "delivery_key", msg.DeliveryKey)
					return
				}
				if r.Status == NotificationStatusSent || r.Status == NotificationStatusExhausted {
					// A terminal record remains due until its status is visible on the alert.
					r.NextRetryAt = nil
					if err := w.orch.store.UpdateNotification(ctx, r); err != nil {
						w.orch.logger.WarnContext(ctx, "confirm notification status publication failed", "error", err, "delivery_key", msg.DeliveryKey)
					}
				}
			}
			mu.Lock()
			processed++
			mu.Unlock()
		}(rec)
	}
	wg.Wait()
	return processed, nil
}

// CallbackWorker retries accepted callbacks after the corresponding execution step becomes visible.
type CallbackWorker struct {
	orch    *Orchestrator
	afterID uint64
}

func (w *CallbackWorker) Name() string { return "callback_worker" }

func (w *CallbackWorker) Run(ctx context.Context) error {
	return runPeriodic(ctx, 5*time.Second, w.orch.now, w.RunOnce)
}

func (w *CallbackWorker) RunOnce(ctx context.Context, _ time.Time) (int, error) {
	receipts, err := w.orch.store.ListPendingReceipts(ctx, "callback_event", w.afterID, defaultWorkerBatchSize)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, receipt := range receipts {
		w.afterID = receipt.ID
		var evt CallbackEvent
		if err := json.Unmarshal([]byte(receipt.RequestJSON), &evt); err != nil || evt.BKTenantID != receipt.BKTenantID {
			w.orch.logger.Warn("invalid stored callback", "receipt_id", receipt.ID)
			continue
		}
		result, err := w.orch.HandleCallback(ctx, evt)
		if err != nil {
			w.orch.logger.Warn("callback could not settle", "receipt_id", receipt.ID, "bk_tenant_id", receipt.BKTenantID, "error", err)
			continue
		}
		if result.OK && !result.Pending {
			processed++
		}
	}
	if len(receipts) < defaultWorkerBatchSize {
		w.afterID = 0
	}
	return processed, nil
}

// WorkerSet 打包五类异步后台 Worker，便于 linkd run handle 进程统一启动与优雅退出。
type WorkerSet struct {
	Upgrade       *UpgradeWorker
	Reminder      *ReminderWorker
	Healing       *HealingWorker
	TicketPolling *TicketPollingWorker
	Notify        *NotifyWorker
	Callback      *CallbackWorker
}

// NewWorkerSet 基于 HandleWorkersConfig 构造后台 Worker。
func NewWorkerSet(orch *Orchestrator, cfg config.HandleWorkersConfig) *WorkerSet {
	cfg = cfg.WithDefaults()
	return &WorkerSet{
		Upgrade:       NewUpgradeWorker(orch, cfg.UpgradeInterval(), defaultWorkerBatchSize),
		Reminder:      NewReminderWorker(orch, cfg.ReminderInterval(), defaultWorkerBatchSize),
		Healing:       NewHealingWorker(orch, cfg.HealingPollInterval(), defaultWorkerBatchSize),
		TicketPolling: NewTicketPollingWorker(orch, cfg.TicketPollInterval(), defaultWorkerBatchSize),
		Notify:        NewNotifyWorker(orch, 5*time.Second, cfg.NotifyConcurrency, defaultWorkerBatchSize),
		Callback:      &CallbackWorker{orch: orch},
	}
}

// Run 并发运行全部 Worker，并在 ctx 取消时等待全部退出。
func (s *WorkerSet) Run(ctx context.Context) error {
	workers := []Worker{s.Upgrade, s.Reminder, s.Healing, s.TicketPolling, s.Notify}
	if s.Callback != nil {
		workers = append(workers, s.Callback)
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		if w == nil {
			continue
		}
		wg.Add(1)
		go func(worker Worker) {
			defer wg.Done()
			_ = worker.Run(ctx)
		}(w)
	}
	wg.Wait()
	return nil
}
