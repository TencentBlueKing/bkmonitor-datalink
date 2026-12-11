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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"linkd/internal/handle/storage"
)

const (
	defaultLeaseTTL           = 30 * time.Second
	defaultTicketPollInterval = 30 * time.Second
	defaultHealPollInterval   = 15 * time.Second
	defaultNotifyMaxRetries   = 3
)

// OrchestratorDependencies 聚合 Handle 核心编排器所需的全部窄接口依赖与运行预算。
type OrchestratorDependencies struct {
	Store              storage.Store
	Alerts             AlertViewReader
	Updater            AlertDisposalUpdater
	Evaluator          PolicyEvaluator
	Assignees          AssigneeResolver
	Closer             CloseAlertClient
	Executor           ActionExecutor
	Notifier           Notifier
	Leases             LeaseManager
	OwnershipMode      OwnershipMode
	Logger             *slog.Logger
	Now                func() time.Time
	LeaseTTL           time.Duration
	TicketPollInterval time.Duration
	HealPollInterval   time.Duration
	NotifyMaxRetries   int
	// DisableImmediateNotify 为 true 时仅落盘 handle_notifications，统一由 NotifyWorker 异步外发。
	DisableImmediateNotify bool
}

// Orchestrator 是 Linkd 2.0 Handle 进程的核心编排引擎，同时承载 ExecutionSettler 结算能力。
// 所有状态推进均在按 (bk_tenant_id, alert_id) 隔离的租约内执行。
type Orchestrator struct {
	store                  storage.Store
	alerts                 AlertViewReader
	updater                AlertDisposalUpdater
	evaluator              PolicyEvaluator
	assignees              AssigneeResolver
	closer                 CloseAlertClient
	executor               ActionExecutor
	notifier               Notifier
	leases                 LeaseManager
	ownership              *OwnershipRouter
	logger                 *slog.Logger
	now                    func() time.Time
	leaseTTL               time.Duration
	ticketPollInterval     time.Duration
	healPollInterval       time.Duration
	notifyMaxRetries       int
	disableImmediateNotify bool
}

// NewOrchestrator 校验核心依赖并构造 Orchestrator。
func NewOrchestrator(deps OrchestratorDependencies) (*Orchestrator, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("handle orchestrator: store is required")
	}
	if deps.Alerts == nil {
		return nil, fmt.Errorf("handle orchestrator: alert view reader is required")
	}
	if deps.Updater == nil {
		return nil, fmt.Errorf("handle orchestrator: alert disposal updater is required")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	assignees := deps.Assignees
	if assignees == nil {
		assignees = DirectAssigneeResolver{}
	}
	leases := deps.Leases
	if leases == nil {
		leases = NewMemoryLeaseManager(nowFn)
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	leaseTTL := deps.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	ticketPoll := deps.TicketPollInterval
	if ticketPoll <= 0 {
		ticketPoll = defaultTicketPollInterval
	}
	healPoll := deps.HealPollInterval
	if healPoll <= 0 {
		healPoll = defaultHealPollInterval
	}
	notifyRetries := deps.NotifyMaxRetries
	if notifyRetries <= 0 {
		notifyRetries = defaultNotifyMaxRetries
	}

	return &Orchestrator{
		store:                  deps.Store,
		alerts:                 deps.Alerts,
		updater:                deps.Updater,
		evaluator:              deps.Evaluator,
		assignees:              assignees,
		closer:                 deps.Closer,
		executor:               deps.Executor,
		notifier:               deps.Notifier,
		leases:                 leases,
		ownership:              NewOwnershipRouter(deps.Store, deps.OwnershipMode, nowFn),
		logger:                 logger,
		now:                    nowFn,
		leaseTTL:               leaseTTL,
		ticketPollInterval:     ticketPoll,
		healPollInterval:       healPoll,
		notifyMaxRetries:       notifyRetries,
		disableImmediateNotify: deps.DisableImmediateNotify,
	}, nil
}

// Store 返回底层持久化存储（供 Worker 复用同一存储句柄）。
func (o *Orchestrator) Store() storage.Store { return o.store }

// HandleTrigger 处理来自 Lifecycle 的单条处置触发：
// 归属路由 → 抢占告警租约 → 终态收尾或决策幂等冻结 → 五级仲裁 → 执行四大处置动作。
func (o *Orchestrator) HandleTrigger(ctx context.Context, req TriggerRequest) (TriggerResult, error) {
	if strings.TrimSpace(req.BKTenantID) == "" || strings.TrimSpace(req.AlertID) == "" || strings.TrimSpace(req.ActionID) == "" {
		return TriggerResult{}, fmt.Errorf("%w: bk_tenant_id, alert_id and action_id are required", ErrInvalidInput)
	}
	if req.EvaluatedAt.IsZero() {
		req.EvaluatedAt = o.now()
	}
	if req.TriggerCause == "" {
		req.TriggerCause = TriggerCauseActivated
	}

	res := TriggerResult{
		BKTenantID: req.BKTenantID,
		AlertID:    req.AlertID,
		ActionID:   req.ActionID,
	}

	shouldHandle, _, err := o.ownership.ShouldHandle(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return res, err
	}
	if !shouldHandle {
		res.OwnedByOther = true
		return res, nil
	}

	lease, err := o.leases.Acquire(ctx, req.BKTenantID, req.AlertID, o.leaseTTL)
	if err != nil {
		return res, err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()

	alert, err := o.alerts.GetAlertView(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return res, fmt.Errorf("read alert view: %w", err)
	}

	// 监控恢复或已关闭终态只做收尾：撤销所有待办提醒与升级，绝不新建工单或自愈。
	if req.TriggerCause == TriggerCauseRecovered || req.TriggerCause == TriggerCauseClosed || alert.IsLifecycleTerminal() {
		if err := o.handleTerminalTriggerLocked(ctx, req, alert); err != nil {
			return res, err
		}
		if alert.Disposal != nil {
			res.DisposalStatus = alert.Disposal.Status
		}
		return res, nil
	}

	// 1. 查询或原子冻结本次 (bk_tenant_id, action_id) 决策。
	decision, created, err := o.loadOrFreezeDecisionLocked(ctx, req, alert)
	if err != nil {
		return res, err
	}
	res.Matched = decision.Matched
	res.PolicyID = decision.PolicyID
	res.RuleID = decision.RuleID
	res.Action = ActionType(decision.Action)

	// 同一 (bk_tenant_id, action_id) 已进入运行态、待审批或终态时直接复用冻结结论，保证重放幂等。
	if !created && decision.Status != DecisionStatusFrozen {
		res.ReusedFrozen = true
		if alert.Disposal != nil {
			res.DisposalStatus = alert.Disposal.Status
		}
		return res, nil
	}

	var plan FrozenPlan
	if err := json.Unmarshal([]byte(decision.FrozenPlanJSON), &plan); err != nil {
		return res, fmt.Errorf("decode frozen plan: %w", err)
	}

	// 2. 无策略命中兜底：有处理人进 waiting，无处理人进 unassigned。
	if !plan.Matched || plan.Rule == nil {
		status := DisposalStatusUnassigned
		var existingAssignees []string
		if alert.Disposal != nil && len(alert.Disposal.Assignees) > 0 {
			status = DisposalStatusWaiting
			existingAssignees = slices.Clone(alert.Disposal.Assignees)
		}
		now := o.now()
		disposal := AlertDisposal{
			Status:    status,
			Assignees: existingAssignees,
			UpdatedAt: now,
			Summary:   "no handle policy matched; fallback routing applied",
		}
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
			return res, fmt.Errorf("update fallback disposal: %w", err)
		}
		_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusCompleted, now)
		res.DisposalStatus = status
		return res, nil
	}

	rule := *plan.Rule
	switch rule.Action {
	case ActionAutoClose:
		status, err := o.executeAutoCloseLocked(ctx, req, rule, alert)
		res.DisposalStatus = status
		return res, err
	case ActionDispatch:
		status, err := o.executeDispatchLocked(ctx, req, rule, alert)
		res.DisposalStatus = status
		return res, err
	case ActionCreateTicket:
		status, err := o.executeCreateTicketLocked(ctx, req, rule, alert)
		res.DisposalStatus = status
		return res, err
	case ActionAutoHeal:
		status, err := o.executeAutoHealLocked(ctx, req, rule, alert)
		res.DisposalStatus = status
		return res, err
	default:
		return res, fmt.Errorf("%w: unsupported handle action %q", ErrInvalidInput, rule.Action)
	}
}

func (o *Orchestrator) handleTerminalTriggerLocked(ctx context.Context, req TriggerRequest, alert AlertView) error {
	now := o.now()
	if err := o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, nil, now); err != nil {
		return err
	}
	if err := o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now); err != nil {
		return err
	}
	steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if step.Status == StepStatusWaitingApproval || step.Status == StepStatusPending || step.Status == StepStatusApproved {
			step.Status = StepStatusCancelled
			step.NextPollAt = nil
			step.UpdatedAt = now
			_ = o.store.UpdateStepExecution(ctx, step)
		}
	}
	// 若此前存在冻结策略配置了恢复通知场景，则按冻结通知渠道补发恢复通知。
	latest, found, err := o.store.GetLatestDecisionByAlert(ctx, req.BKTenantID, req.AlertID)
	if err == nil && found && latest.Matched {
		var plan FrozenPlan
		if json.Unmarshal([]byte(latest.FrozenPlanJSON), &plan) == nil && plan.Rule != nil {
			if containsString(plan.Rule.Notify.Scenes, "recovered") && req.TriggerCause == TriggerCauseRecovered {
				var recipients []string
				if alert.Disposal != nil {
					recipients = alert.Disposal.Assignees
				}
				o.enqueueAndMaybeSend(ctx, req.BKTenantID, req.AlertID, req.ActionID, "recovered", 1, plan.Rule.Notify, recipients, alert, "alert recovered")
			}
		}
	}
	return nil
}

func (o *Orchestrator) loadOrFreezeDecisionLocked(ctx context.Context, req TriggerRequest, alert AlertView) (storage.ExecuteDecisionRecord, bool, error) {
	if existing, found, err := o.store.GetDecision(ctx, req.BKTenantID, req.ActionID); err != nil {
		return storage.ExecuteDecisionRecord{}, false, err
	} else if found {
		return existing, false, nil
	}

	var matched []MatchedHandleRule
	if o.evaluator != nil {
		var err error
		matched, err = o.evaluator.Evaluate(ctx, req, alert)
		if err != nil {
			return storage.ExecuteDecisionRecord{}, false, fmt.Errorf("evaluate handle policies: %w", err)
		}
	}

	winner, hasWinner := Arbitrate(matched)
	plan := FrozenPlan{
		Matched:      hasWinner,
		TriggerCause: req.TriggerCause,
		EvaluatedAt:  req.EvaluatedAt.UTC(),
	}
	now := o.now()
	rec := storage.ExecuteDecisionRecord{
		BKTenantID: req.BKTenantID,
		AlertID:    req.AlertID,
		ActionID:   req.ActionID,
		ExecuteKey: BuildExecuteKey(req.BKTenantID, req.AlertID, req.ActionID),
		Matched:    hasWinner,
		Status:     DecisionStatusFrozen,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if hasWinner {
		ruleCopy := winner
		plan.Rule = &ruleCopy
		rec.PolicyID = winner.PolicyID
		rec.PolicyVersion = winner.PolicyVersion
		rec.RuleID = winner.RuleID
		rec.Priority = winner.Priority
		rec.Action = string(winner.Action)
	}
	rawPlan, err := json.Marshal(plan)
	if err != nil {
		return storage.ExecuteDecisionRecord{}, false, fmt.Errorf("marshal frozen plan: %w", err)
	}
	rec.FrozenPlanJSON = string(rawPlan)

	frozen, created, err := o.store.FreezeDecision(ctx, rec)
	if err != nil {
		return storage.ExecuteDecisionRecord{}, false, err
	}
	return frozen, created, nil
}

func (o *Orchestrator) executeAutoCloseLocked(ctx context.Context, req TriggerRequest, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	if o.closer == nil {
		return "", fmt.Errorf("handle orchestrator: close alert client is not configured")
	}
	reason := strings.TrimSpace(rule.Reason)
	if reason == "" {
		reason = "auto closed by alert handle policy"
	}
	renderedReason, err := RenderTemplate(reason, alert.LookupField)
	if err != nil {
		renderedReason = reason
	}

	if err := o.closer.CloseAlert(ctx, CloseAlertCommand{
		BKTenantID:   req.BKTenantID,
		AlertID:      req.AlertID,
		OperationID:  "auto_close:" + req.ActionID,
		OperatorKind: "system",
		Reason:       renderedReason,
		CloseSource:  "auto_close",
	}); err != nil {
		return "", fmt.Errorf("auto close alert: %w", err)
	}

	now := o.now()
	_ = o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, nil, now)
	_ = o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now)

	disposal := AlertDisposal{
		Status:    DisposalStatusAutoClosed,
		Action:    ActionAutoClose,
		PolicyID:  rule.PolicyID,
		UpdatedAt: now,
		Summary:   renderedReason,
	}
	if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
		return "", fmt.Errorf("update auto_closed disposal: %w", err)
	}

	scenes := rule.Notify.Scenes
	if len(scenes) == 0 && (len(rule.Notify.Methods) > 0 || len(rule.Notify.Robots) > 0) {
		scenes = []string{"auto_resolve"}
	}
	for _, scene := range scenes {
		recipients, _ := o.assignees.ResolveAssignees(ctx, req.BKTenantID, rule.Assignees, now)
		if len(recipients) == 0 && len(rule.Notify.Methods) > 0 {
			recipients = []string{"system"}
		}
		o.enqueueAndMaybeSend(ctx, req.BKTenantID, req.AlertID, req.ActionID, scene, 1, rule.Notify, recipients, alert, renderedReason)
	}

	_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusCompleted, now)
	return DisposalStatusAutoClosed, nil
}

type reminderPayload struct {
	Assignees []string   `json:"assignees,omitempty"`
	Remark    string     `json:"remark,omitempty"`
	Notify    NotifyPlan `json:"notify,omitempty"`
}

func (o *Orchestrator) executeDispatchLocked(ctx context.Context, req TriggerRequest, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	now := o.now()
	assignees, err := o.assignees.ResolveAssignees(ctx, req.BKTenantID, rule.Assignees, now)
	if err != nil {
		return "", fmt.Errorf("resolve dispatch assignees: %w", err)
	}
	status := DisposalStatusUnassigned
	if len(assignees) > 0 {
		status = DisposalStatusWaiting
	}

	remark, err := RenderTemplate(rule.Remark, alert.LookupField)
	if err != nil {
		return "", fmt.Errorf("render dispatch remark: %w", err)
	}

	disposal := AlertDisposal{
		Status:    status,
		Action:    ActionDispatch,
		PolicyID:  rule.PolicyID,
		Assignees: assignees,
		UpdatedAt: now,
		Summary:   remark,
	}
	if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
		return "", fmt.Errorf("update dispatch disposal: %w", err)
	}

	payloadRaw, _ := json.Marshal(reminderPayload{
		Assignees: assignees,
		Remark:    remark,
		Notify:    rule.Notify,
	})

	// 1. 延迟首发通知或立即外发分派通知。
	if rule.Notify.DelaySeconds > 0 {
		if _, err := o.store.CreateReminder(ctx, storage.ReminderRecord{
			BKTenantID:      req.BKTenantID,
			AlertID:         req.AlertID,
			ActionID:        req.ActionID,
			Kind:            ReminderKindDelayInitial,
			IntervalMinutes: 0,
			NextRemindAt:    now.Add(time.Duration(rule.Notify.DelaySeconds) * time.Second),
			Active:          true,
			PayloadJSON:     string(payloadRaw),
			CreatedAt:       now,
			UpdatedAt:       now,
		}); err != nil {
			return "", fmt.Errorf("schedule delay initial reminder: %w", err)
		}
	} else {
		o.enqueueAndMaybeSend(ctx, req.BKTenantID, req.AlertID, req.ActionID, "dispatch", 1, rule.Notify, assignees, alert, remark)
	}

	// 2. 未响应周期提醒（仅 waiting 状态登记）。
	if rule.Notify.NotResponseRemindMinutes > 0 && status == DisposalStatusWaiting {
		if _, err := o.store.CreateReminder(ctx, storage.ReminderRecord{
			BKTenantID:      req.BKTenantID,
			AlertID:         req.AlertID,
			ActionID:        req.ActionID,
			Kind:            ReminderKindNotResponse,
			IntervalMinutes: rule.Notify.NotResponseRemindMinutes,
			NextRemindAt:    now.Add(time.Duration(rule.Notify.NotResponseRemindMinutes) * time.Minute),
			Active:          true,
			PayloadJSON:     string(payloadRaw),
			CreatedAt:       now,
			UpdatedAt:       now,
		}); err != nil {
			return "", fmt.Errorf("schedule not_response reminder: %w", err)
		}
	}

	// 3. 未关闭周期提醒。
	if rule.Notify.NotCloseRemindMinutes > 0 {
		if _, err := o.store.CreateReminder(ctx, storage.ReminderRecord{
			BKTenantID:      req.BKTenantID,
			AlertID:         req.AlertID,
			ActionID:        req.ActionID,
			Kind:            ReminderKindNotClose,
			IntervalMinutes: rule.Notify.NotCloseRemindMinutes,
			NextRemindAt:    now.Add(time.Duration(rule.Notify.NotCloseRemindMinutes) * time.Minute),
			Active:          true,
			PayloadJSON:     string(payloadRaw),
			CreatedAt:       now,
			UpdatedAt:       now,
		}); err != nil {
			return "", fmt.Errorf("schedule not_close reminder: %w", err)
		}
	}

	// 4. 分派超时升级计划（仅 waiting 状态登记）。
	if rule.Notify.Upgrade != nil && rule.Notify.Upgrade.AfterMinutes > 0 && status == DisposalStatusWaiting {
		targetRaw, _ := json.Marshal(rule.Notify.Upgrade.Assignees)
		if _, err := o.store.CreateUpgrade(ctx, storage.UpgradeRecord{
			BKTenantID:          req.BKTenantID,
			AlertID:             req.AlertID,
			ActionID:            req.ActionID,
			AfterMinutes:        rule.Notify.Upgrade.AfterMinutes,
			UpgradeAt:           now.Add(time.Duration(rule.Notify.Upgrade.AfterMinutes) * time.Minute),
			TargetAssigneesJSON: string(targetRaw),
			CreatedAt:           now,
			UpdatedAt:           now,
		}); err != nil {
			return "", fmt.Errorf("schedule upgrade plan: %w", err)
		}
	}

	_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusCompleted, now)
	return status, nil
}

func (o *Orchestrator) executeCreateTicketLocked(ctx context.Context, req TriggerRequest, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	if o.executor == nil {
		return "", fmt.Errorf("handle orchestrator: action executor is not configured")
	}
	renderedParams, err := RenderParams(rule.Params, alert)
	if err != nil {
		return "", err
	}
	paramsRaw, _ := json.Marshal(renderedParams)
	now := o.now()

	stepID := "ticket:" + req.ActionID
	opID := "ticket:" + req.ActionID
	// 严格遵循“先落本地步骤意图，再发起外部调用”，防止崩溃后重复建单。
	step, created, err := o.store.CreateStepExecution(ctx, storage.StepExecutionRecord{
		BKTenantID:    req.BKTenantID,
		AlertID:       req.AlertID,
		ActionID:      req.ActionID,
		StepID:        stepID,
		OperationID:   opID,
		ActionType:    string(ActionCreateTicket),
		PluginName:    rule.Plugin.Name,
		PluginVersion: rule.Plugin.Version,
		Status:        StepStatusCreating,
		CloseOnFinish: rule.CloseAlertOnFinish,
		ParamsJSON:    string(paramsRaw),
		ResultJSON:    `{}`,
		CreatedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		return "", fmt.Errorf("persist create_ticket intent: %w", err)
	}
	if !created && step.Status != StepStatusCreating {
		if alert.Disposal != nil {
			return alert.Disposal.Status, nil
		}
		return DisposalStatusTicket, nil
	}

	resp, execErr := o.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:     req.BKTenantID,
		AlertID:        req.AlertID,
		ActionID:       req.ActionID,
		StepID:         step.StepID,
		OperationID:    step.OperationID,
		PluginName:     step.PluginName,
		PluginVersion:  step.PluginVersion,
		Capability:     CapabilityCreateTicket,
		TicketSystemID: rule.TicketSystemID,
		TicketFlowID:   rule.TicketFlowID,
		Params:         renderedParams,
		AlertContext:   buildAlertContext(alert),
	})

	now = o.now()
	if execErr == nil && (resp.Outcome == OutcomeAccepted || resp.Outcome == OutcomeSucceeded) && resp.ExternalRef != nil && strings.TrimSpace(resp.ExternalRef.ExternalID) != "" {
		step.ExternalProvider = resp.ExternalRef.Provider
		step.ExternalID = resp.ExternalRef.ExternalID
		step.ExternalURL = resp.ExternalRef.ExternalURL
		step.UpdatedAt = now

		if resp.Outcome == OutcomeSucceeded && normalizeExternalStatus(resp.ExternalRef.Status) == "succeeded" {
			return o.settleStepLocked(ctx, step, "succeeded", resp.AnalysisResult, "", alert, &rule)
		}

		nextPoll := now.Add(o.ticketPollInterval)
		step.Status = StepStatusRunning
		step.NextPollAt = &nextPoll
		if err := o.store.UpdateStepExecution(ctx, step); err != nil {
			return "", err
		}
		disposal := AlertDisposal{
			Status:    DisposalStatusTicket,
			Action:    ActionCreateTicket,
			PolicyID:  rule.PolicyID,
			TicketID:  step.ExternalID,
			TicketURL: step.ExternalURL,
			UpdatedAt: now,
			Summary:   "ticket created and in progress",
		}
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
			return "", fmt.Errorf("update ticket disposal: %w", err)
		}
		_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusRunning, now)
		return DisposalStatusTicket, nil
	}

	// 明确拒绝或返回无效外部单号：回退至 manual 并发送工单失败通知。
	if execErr == nil && (resp.Outcome == OutcomeRejected || resp.ExternalRef == nil || strings.TrimSpace(resp.ExternalRef.ExternalID) == "") {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "create_ticket rejected or missing external_id"
		}
		step.Status = StepStatusRejected
		step.ErrorMsg = reason
		step.NextPollAt = nil
		step.UpdatedAt = now
		_ = o.store.UpdateStepExecution(ctx, step)
		disposal := AlertDisposal{
			Status:    DisposalStatusManual,
			Action:    ActionCreateTicket,
			PolicyID:  rule.PolicyID,
			UpdatedAt: now,
			Summary:   reason,
		}
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
			return "", err
		}
		o.notifyScene(ctx, req.BKTenantID, req.AlertID, req.ActionID, "work_order_failure", rule, alert, reason)
		_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusFailed, now)
		return DisposalStatusManual, nil
	}

	// 超时或结果未知：严禁盲目重发建单，标记 unknown 等待按 operation_id 核查，同时告警兜底回退 manual。
	reason := strings.TrimSpace(resp.Reason)
	if reason == "" && execErr != nil {
		reason = execErr.Error()
	}
	nextPoll := now.Add(o.ticketPollInterval)
	step.Status = StepStatusUnknown
	step.ErrorMsg = reason
	step.NextPollAt = &nextPoll
	step.UpdatedAt = now
	_ = o.store.UpdateStepExecution(ctx, step)

	disposal := AlertDisposal{
		Status:    DisposalStatusManual,
		Action:    ActionCreateTicket,
		PolicyID:  rule.PolicyID,
		UpdatedAt: now,
		Summary:   "ticket creation outcome unknown; pending lookup verification: " + reason,
	}
	if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
		return "", err
	}
	o.notifyScene(ctx, req.BKTenantID, req.AlertID, req.ActionID, "work_order_failure", rule, alert, reason)
	_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusRunning, now)
	return DisposalStatusManual, nil
}

func (o *Orchestrator) executeAutoHealLocked(ctx context.Context, req TriggerRequest, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	renderedParams, err := RenderParams(rule.Params, alert)
	if err != nil {
		return "", err
	}
	paramsRaw, _ := json.Marshal(renderedParams)
	now := o.now()

	stepID := "heal:" + req.ActionID
	opID := "heal:" + req.ActionID

	if rule.NeedApproval {
		approvers, err := o.assignees.ResolveAssignees(ctx, req.BKTenantID, rule.Approvers, now)
		if err != nil {
			return "", fmt.Errorf("resolve heal approvers: %w", err)
		}
		approvalID := "approval:" + req.ActionID
		_, _, err = o.store.CreateStepExecution(ctx, storage.StepExecutionRecord{
			BKTenantID:       req.BKTenantID,
			AlertID:          req.AlertID,
			ActionID:         req.ActionID,
			StepID:           stepID,
			OperationID:      opID,
			ActionType:       string(ActionAutoHeal),
			PluginName:       rule.Plugin.Name,
			PluginVersion:    rule.Plugin.Version,
			ApprovalRecordID: approvalID,
			Status:           StepStatusWaitingApproval,
			MaxRetries:       max(rule.RetryTimes, 0),
			CloseOnFinish:    rule.CloseAlertOnFinish,
			ParamsJSON:       string(paramsRaw),
			ResultJSON:       `{}`,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
		if err != nil {
			return "", fmt.Errorf("persist heal approval step: %w", err)
		}
		disposal := AlertDisposal{
			Status:           DisposalStatusApproval,
			Action:           ActionAutoHeal,
			PolicyID:         rule.PolicyID,
			Assignees:        approvers,
			ApprovalRecordID: approvalID,
			UpdatedAt:        now,
			Summary:          "auto heal waiting for approval",
		}
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, disposal); err != nil {
			return "", fmt.Errorf("update approval disposal: %w", err)
		}
		o.enqueueAndMaybeSend(ctx, req.BKTenantID, req.AlertID, req.ActionID, "self_heal_approval", 1, rule.Notify, approvers, alert, "auto heal approval required")
		_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, req.ActionID, DecisionStatusWaitingApproval, now)
		return DisposalStatusApproval, nil
	}

	step, _, err := o.store.CreateStepExecution(ctx, storage.StepExecutionRecord{
		BKTenantID:    req.BKTenantID,
		AlertID:       req.AlertID,
		ActionID:      req.ActionID,
		StepID:        stepID,
		OperationID:   opID,
		ActionType:    string(ActionAutoHeal),
		PluginName:    rule.Plugin.Name,
		PluginVersion: rule.Plugin.Version,
		Status:        StepStatusApproved,
		MaxRetries:    max(rule.RetryTimes, 0),
		CloseOnFinish: rule.CloseAlertOnFinish,
		ParamsJSON:    string(paramsRaw),
		ResultJSON:    `{}`,
		CreatedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		return "", fmt.Errorf("persist auto_heal step: %w", err)
	}
	return o.startHealStepLocked(ctx, step, rule, alert)
}

func (o *Orchestrator) startHealStepLocked(ctx context.Context, step storage.StepExecutionRecord, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	if o.executor == nil {
		return "", fmt.Errorf("handle orchestrator: action executor is not configured")
	}
	var params map[string]string
	_ = json.Unmarshal([]byte(step.ParamsJSON), &params)

	now := o.now()
	step.Status = StepStatusStarting
	step.UpdatedAt = now
	if err := o.store.UpdateStepExecution(ctx, step); err != nil {
		return "", err
	}

	attemptOpID := step.OperationID
	if step.RetryCount > 0 {
		attemptOpID = fmt.Sprintf("%s:retry:%d", step.OperationID, step.RetryCount)
	}

	resp, execErr := o.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:    step.BKTenantID,
		AlertID:       step.AlertID,
		ActionID:      step.ActionID,
		StepID:        step.StepID,
		OperationID:   attemptOpID,
		PluginName:    step.PluginName,
		PluginVersion: step.PluginVersion,
		Capability:    CapabilityStartHeal,
		HealFlowID:    rule.HealFlowID,
		Params:        params,
		AlertContext:  buildAlertContext(alert),
	})

	now = o.now()
	if execErr == nil && resp.Outcome == OutcomeAccepted && resp.ExternalRef != nil && strings.TrimSpace(resp.ExternalRef.ExternalID) != "" {
		nextPoll := now.Add(o.healPollInterval)
		step.ExternalProvider = resp.ExternalRef.Provider
		step.ExternalID = resp.ExternalRef.ExternalID
		step.ExternalURL = resp.ExternalRef.ExternalURL
		step.Status = StepStatusRunning
		step.NextPollAt = &nextPoll
		step.UpdatedAt = now
		if err := o.store.UpdateStepExecution(ctx, step); err != nil {
			return "", err
		}
		disposal := AlertDisposal{
			Status:     DisposalStatusHealing,
			Action:     ActionAutoHeal,
			PolicyID:   rule.PolicyID,
			HealTaskID: step.ExternalID,
			UpdatedAt:  now,
			Summary:    "auto heal running",
		}
		if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
			return "", err
		}
		_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
		return DisposalStatusHealing, nil
	}

	if execErr == nil && resp.Outcome == OutcomeSucceeded {
		if resp.ExternalRef != nil {
			step.ExternalProvider = resp.ExternalRef.Provider
			step.ExternalID = resp.ExternalRef.ExternalID
			step.ExternalURL = resp.ExternalRef.ExternalURL
		}
		return o.settleStepLocked(ctx, step, "succeeded", resp.AnalysisResult, "", alert, &rule)
	}

	if execErr == nil && resp.Outcome == OutcomeRejected {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "start_heal rejected"
		}
		return o.settleStepLocked(ctx, step, "failed", nil, reason, alert, &rule)
	}

	// 网络超时/5xx 结果未知不消耗业务重试次数，转由 HealingWorker 核查。
	reason := strings.TrimSpace(resp.Reason)
	if reason == "" && execErr != nil {
		reason = execErr.Error()
	}
	nextPoll := now.Add(o.healPollInterval)
	step.Status = StepStatusUnknown
	step.ErrorMsg = reason
	step.NextPollAt = &nextPoll
	step.UpdatedAt = now
	_ = o.store.UpdateStepExecution(ctx, step)
	disposal := AlertDisposal{
		Status:     DisposalStatusHealing,
		Action:     ActionAutoHeal,
		PolicyID:   rule.PolicyID,
		HealTaskID: step.ExternalID,
		UpdatedAt:  now,
		Summary:    "auto heal start status unknown; pending verification",
	}
	_ = o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal)
	_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
	return DisposalStatusHealing, nil
}

// ApplyDispositionOperation 处理人工处置操作（claim / respond / manual_dispatch / approve / reject / manual_close）。
// 严格执行 (bk_tenant_id, alert_id, operation_id) 幂等去重与同键异参冲突检测。
func (o *Orchestrator) ApplyDispositionOperation(ctx context.Context, req DispositionOperationRequest) (DispositionOperationResponse, error) {
	if strings.TrimSpace(req.BKTenantID) == "" || strings.TrimSpace(req.AlertID) == "" || strings.TrimSpace(req.OperationID) == "" || req.Action == "" {
		return DispositionOperationResponse{}, fmt.Errorf("%w: bk_tenant_id, alert_id, operation_id and action are required", ErrInvalidInput)
	}
	switch req.Action {
	case ManualActionClaim, ManualActionRespond, ManualActionManualDispatch, ManualActionApprove, ManualActionReject, ManualActionManualClose:
	default:
		return DispositionOperationResponse{}, fmt.Errorf("%w: unsupported manual action %q", ErrInvalidInput, req.Action)
	}
	if req.Action == ManualActionManualDispatch && len(req.Assignees) == 0 {
		return DispositionOperationResponse{}, fmt.Errorf("%w: manual_dispatch requires non-empty assignees", ErrInvalidInput)
	}

	lease, err := o.leases.Acquire(ctx, req.BKTenantID, req.AlertID, o.leaseTTL)
	if err != nil {
		return DispositionOperationResponse{}, err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()

	// 幂等操作去重：同键同参直接返回幂等成功，同键异参返回冲突。
	digest := digestDispositionOperation(req)
	receipt, created, err := o.store.RecordReceipt(ctx, storage.OperationReceiptRecord{
		BKTenantID:    req.BKTenantID,
		Scope:         "manual_op",
		ReceiptKey:    req.AlertID + ":" + req.OperationID,
		RequestDigest: digest,
		CreatedAt:     o.now(),
	})
	if err != nil {
		return DispositionOperationResponse{}, err
	}
	if !created {
		if receipt.RequestDigest != digest {
			return DispositionOperationResponse{}, ErrOperationConflict
		}
		alert, getErr := o.alerts.GetAlertView(ctx, req.BKTenantID, req.AlertID)
		resp := DispositionOperationResponse{
			OK:          true,
			Idempotent:  true,
			AlertID:     req.AlertID,
			OperationID: req.OperationID,
		}
		if getErr == nil && alert.Disposal != nil {
			resp.DisposalStatus = alert.Disposal.Status
			resp.Assignees = slices.Clone(alert.Disposal.Assignees)
			resp.HealTaskID = alert.Disposal.HealTaskID
		}
		return resp, nil
	}

	alert, err := o.alerts.GetAlertView(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return DispositionOperationResponse{}, fmt.Errorf("read alert view: %w", err)
	}
	if alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal()) {
		return DispositionOperationResponse{}, ErrAlertAlreadyClosed
	}

	now := o.now()
	if !req.OccurredAt.IsZero() {
		now = req.OccurredAt.UTC()
	}

	current := AlertDisposal{Status: DisposalStatusUnassigned}
	if alert.Disposal != nil {
		current = *alert.Disposal
		current.Assignees = slices.Clone(alert.Disposal.Assignees)
	}

	switch req.Action {
	case ManualActionClaim:
		if current.Status != DisposalStatusUnassigned && current.Status != DisposalStatusWaiting && current.Status != DisposalStatusHealFailed {
			return DispositionOperationResponse{}, fmt.Errorf("%w: cannot claim alert from %q", ErrInvalidStateTransition, current.Status)
		}
		operator := strings.TrimSpace(req.Operator)
		if operator == "" {
			return DispositionOperationResponse{}, fmt.Errorf("%w: claim requires operator", ErrInvalidInput)
		}
		current.Status = DisposalStatusManual
		current.Assignees = []string{operator}
		current.Responder = operator
		current.UpdatedAt = now
		current.Summary = firstNonEmpty(req.Reason, "claimed by "+operator)
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}
		_ = o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, []string{ReminderKindNotResponse}, now)
		_ = o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now)

	case ManualActionRespond:
		if current.Status != DisposalStatusWaiting && current.Status != DisposalStatusUnassigned {
			return DispositionOperationResponse{}, fmt.Errorf("%w: cannot respond alert from %q", ErrInvalidStateTransition, current.Status)
		}
		operator := strings.TrimSpace(req.Operator)
		if operator == "" {
			return DispositionOperationResponse{}, fmt.Errorf("%w: respond requires operator", ErrInvalidInput)
		}
		current.Status = DisposalStatusManual
		current.Responder = operator
		current.Assignees = mergeUniqueStrings(current.Assignees, []string{operator})
		current.UpdatedAt = now
		current.Summary = firstNonEmpty(req.Reason, "responded by "+operator)
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}
		_ = o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, []string{ReminderKindNotResponse}, now)
		_ = o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now)

	case ManualActionManualDispatch:
		if current.Status != DisposalStatusUnassigned && current.Status != DisposalStatusWaiting && current.Status != DisposalStatusManual && current.Status != DisposalStatusHealFailed {
			return DispositionOperationResponse{}, fmt.Errorf("%w: cannot manual_dispatch alert from %q", ErrInvalidStateTransition, current.Status)
		}
		current.Status = DisposalStatusWaiting
		current.Assignees = mergeUniqueStrings(nil, req.Assignees)
		current.UpdatedAt = now
		current.Summary = firstNonEmpty(req.Reason, "manually dispatched")
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}

	case ManualActionApprove:
		if current.Status != DisposalStatusApproval {
			return DispositionOperationResponse{}, fmt.Errorf("%w: approve requires approval status, got %q", ErrInvalidStateTransition, current.Status)
		}
		if req.ApprovalRecordID != "" && current.ApprovalRecordID != "" && req.ApprovalRecordID != current.ApprovalRecordID {
			return DispositionOperationResponse{}, fmt.Errorf("%w: approval_record_id mismatch", ErrInvalidStateTransition)
		}
		if len(current.Assignees) > 0 && strings.TrimSpace(req.Operator) != "" && !containsString(current.Assignees, req.Operator) {
			return DispositionOperationResponse{}, fmt.Errorf("%w: operator %q is not in frozen approvers", ErrForbidden, req.Operator)
		}
		step, found, err := o.findWaitingApprovalStepLocked(ctx, req.BKTenantID, req.AlertID)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		if !found {
			return DispositionOperationResponse{}, fmt.Errorf("%w: waiting approval step not found", ErrNotFound)
		}
		rule, err := o.loadFrozenRuleLocked(ctx, req.BKTenantID, step.ActionID)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		step.Status = StepStatusApproved
		step.UpdatedAt = now
		if err := o.store.UpdateStepExecution(ctx, step); err != nil {
			return DispositionOperationResponse{}, err
		}
		nextStatus, err := o.startHealStepLocked(ctx, step, rule, alert)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		updatedStep, _, _ := o.store.GetStepExecution(ctx, req.BKTenantID, step.StepID)
		return DispositionOperationResponse{
			OK:             true,
			AlertID:        req.AlertID,
			OperationID:    req.OperationID,
			DisposalStatus: nextStatus,
			Assignees:      current.Assignees,
			HealTaskID:     updatedStep.ExternalID,
		}, nil

	case ManualActionReject:
		if current.Status != DisposalStatusApproval {
			return DispositionOperationResponse{}, fmt.Errorf("%w: reject requires approval status, got %q", ErrInvalidStateTransition, current.Status)
		}
		if req.ApprovalRecordID != "" && current.ApprovalRecordID != "" && req.ApprovalRecordID != current.ApprovalRecordID {
			return DispositionOperationResponse{}, fmt.Errorf("%w: approval_record_id mismatch", ErrInvalidStateTransition)
		}
		if len(current.Assignees) > 0 && strings.TrimSpace(req.Operator) != "" && !containsString(current.Assignees, req.Operator) {
			return DispositionOperationResponse{}, fmt.Errorf("%w: operator %q is not in frozen approvers", ErrForbidden, req.Operator)
		}
		step, found, err := o.findWaitingApprovalStepLocked(ctx, req.BKTenantID, req.AlertID)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		if found {
			step.Status = StepStatusRejected
			step.ErrorMsg = firstNonEmpty(req.Reason, "approval rejected by "+req.Operator)
			step.NextPollAt = nil
			step.UpdatedAt = now
			_ = o.store.UpdateStepExecution(ctx, step)
			_ = o.store.UpdateDecisionStatus(ctx, req.BKTenantID, step.ActionID, DecisionStatusCompleted, now)
		}
		current.Status = DisposalStatusManual
		current.Responder = strings.TrimSpace(req.Operator)
		current.UpdatedAt = now
		current.Summary = firstNonEmpty(req.Reason, "approval rejected; switched to manual")
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}

	case ManualActionManualClose:
		if o.closer == nil {
			return DispositionOperationResponse{}, fmt.Errorf("handle orchestrator: close alert client is not configured")
		}
		operator := strings.TrimSpace(req.Operator)
		reason := firstNonEmpty(req.Reason, "manual close")
		if err := o.closer.CloseAlert(ctx, CloseAlertCommand{
			BKTenantID:   req.BKTenantID,
			AlertID:      req.AlertID,
			OperationID:  "manual_close:" + req.OperationID,
			OperatorKind: "user",
			Operator:     operator,
			Reason:       reason,
			CloseSource:  "manual_close",
		}); err != nil {
			return DispositionOperationResponse{}, fmt.Errorf("manual close alert: %w", err)
		}
		_ = o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, nil, now)
		_ = o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now)
		current.Status = DisposalStatusManualClosed
		if operator != "" {
			current.Responder = operator
		}
		current.UpdatedAt = now
		current.Summary = reason
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}
	}

	return DispositionOperationResponse{
		OK:             true,
		AlertID:        req.AlertID,
		OperationID:    req.OperationID,
		DisposalStatus: current.Status,
		Assignees:      current.Assignees,
		HealTaskID:     current.HealTaskID,
	}, nil
}

// HandleCallback 接收外部工单或自愈系统的归一化回调并驱动统一结算器 ExecutionSettler。
func (o *Orchestrator) HandleCallback(ctx context.Context, evt CallbackEvent) (CallbackResponse, error) {
	if strings.TrimSpace(evt.BKTenantID) == "" || strings.TrimSpace(evt.EventID) == "" || strings.TrimSpace(evt.Status) == "" {
		return CallbackResponse{}, fmt.Errorf("%w: bk_tenant_id, event_id and status are required", ErrInvalidInput)
	}
	if strings.TrimSpace(evt.ExternalID) == "" && strings.TrimSpace(evt.OperationID) == "" {
		return CallbackResponse{}, fmt.Errorf("%w: external_id or operation_id is required", ErrInvalidInput)
	}

	// 按 (bk_tenant_id, provider, event_id) 持久化回调去重。
	receiptKey := evt.Provider + ":" + evt.EventID
	_, created, err := o.store.RecordReceipt(ctx, storage.OperationReceiptRecord{
		BKTenantID:    evt.BKTenantID,
		Scope:         "callback",
		ReceiptKey:    receiptKey,
		RequestDigest: evt.Status,
		CreatedAt:     o.now(),
	})
	if err != nil {
		return CallbackResponse{}, err
	}
	if !created {
		return CallbackResponse{OK: true, Duplicate: true}, nil
	}

	var (
		step  storage.StepExecutionRecord
		found bool
	)
	if strings.TrimSpace(evt.ExternalID) != "" {
		step, found, err = o.store.GetStepExecutionByExternal(ctx, evt.BKTenantID, evt.Provider, evt.ExternalID)
		if err != nil {
			return CallbackResponse{}, err
		}
	}
	if !found && strings.TrimSpace(evt.OperationID) != "" {
		step, found, err = o.store.GetStepExecutionByOperation(ctx, evt.BKTenantID, evt.OperationID)
		if err != nil {
			return CallbackResponse{}, err
		}
	}
	if !found {
		return CallbackResponse{}, fmt.Errorf("%w: step not found for callback external_id=%q", ErrNotFound, evt.ExternalID)
	}

	lease, err := o.leases.Acquire(ctx, step.BKTenantID, step.AlertID, o.leaseTTL)
	if err != nil {
		return CallbackResponse{}, err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()

	// 在租约内重新加载最新步骤与告警视图，避免与轮询 Worker 竞态。
	step, found, err = o.store.GetStepExecution(ctx, step.BKTenantID, step.StepID)
	if err != nil || !found {
		return CallbackResponse{}, fmt.Errorf("%w: step disappeared", ErrNotFound)
	}
	if step.ExternalID == "" && evt.ExternalID != "" {
		step.ExternalID = evt.ExternalID
	}
	if step.ExternalProvider == "" && evt.Provider != "" {
		step.ExternalProvider = evt.Provider
	}

	alert, err := o.alerts.GetAlertView(ctx, step.BKTenantID, step.AlertID)
	if err != nil {
		return CallbackResponse{}, fmt.Errorf("read alert view for callback: %w", err)
	}
	if alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal()) {
		// 迟到回调绝不重开已终结告警。
		return CallbackResponse{
			OK:             true,
			Ignored:        true,
			StepID:         step.StepID,
			DisposalStatus: currentDisposalStatus(alert),
		}, nil
	}

	rule, _ := o.loadFrozenRuleLocked(ctx, step.BKTenantID, step.ActionID)
	status, err := o.settleStepLocked(ctx, step, evt.Status, evt.Result, evt.ErrorMsg, alert, &rule)
	if err != nil {
		return CallbackResponse{}, err
	}
	return CallbackResponse{
		OK:             true,
		StepID:         step.StepID,
		DisposalStatus: status,
	}, nil
}

// settleStepLocked 是回调与轮询共用的统一结果结算器（ExecutionSettler），调用方必须已持有告警租约。
func (o *Orchestrator) settleStepLocked(
	ctx context.Context,
	step storage.StepExecutionRecord,
	rawStatus string,
	result map[string]any,
	errMsg string,
	alert AlertView,
	rule *MatchedHandleRule,
) (DisposalStatus, error) {
	// 已进入终态的步骤幂等返回，不重复关单或重发通知。
	if step.Status == StepStatusSucceeded || step.Status == StepStatusFailed || step.Status == StepStatusRejected || step.Status == StepStatusCancelled {
		return currentDisposalStatus(alert), nil
	}
	if alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal()) {
		return currentDisposalStatus(alert), nil
	}

	norm := normalizeExternalStatus(rawStatus)
	now := o.now()
	if len(result) > 0 {
		if b, err := json.Marshal(result); err == nil {
			step.ResultJSON = string(b)
		}
	}

	policyID := ""
	if rule != nil {
		policyID = rule.PolicyID
	}

	switch step.ActionType {
	case string(ActionCreateTicket):
		switch norm {
		case "running":
			nextPoll := now.Add(o.ticketPollInterval)
			step.Status = StepStatusRunning
			step.NextPollAt = &nextPoll
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			return DisposalStatusTicket, nil

		case "succeeded":
			step.Status = StepStatusSucceeded
			step.NextPollAt = nil
			step.ErrorMsg = ""
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			nextStatus := DisposalStatusManual
			summary := "ticket finished; switched to manual"
			if step.CloseOnFinish {
				if o.closer == nil {
					return "", fmt.Errorf("handle settler: close alert client is not configured")
				}
				if err := o.closer.CloseAlert(ctx, CloseAlertCommand{
					BKTenantID:   step.BKTenantID,
					AlertID:      step.AlertID,
					OperationID:  "ticket_close:" + step.StepID,
					OperatorKind: "system",
					Reason:       "closed automatically on ticket finish",
					CloseSource:  "ticket_close",
				}); err != nil {
					return "", fmt.Errorf("close alert on ticket finish: %w", err)
				}
				_ = o.store.CancelRemindersByAlert(ctx, step.BKTenantID, step.AlertID, nil, now)
				_ = o.store.CancelUpgradesByAlert(ctx, step.BKTenantID, step.AlertID, now)
				nextStatus = DisposalStatusTicketClosed
				summary = "ticket finished and alert closed"
			}
			disposal := AlertDisposal{
				Status:    nextStatus,
				Action:    ActionCreateTicket,
				PolicyID:  policyID,
				TicketID:  step.ExternalID,
				TicketURL: step.ExternalURL,
				UpdatedAt: now,
				Summary:   summary,
			}
			if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
				return "", err
			}
			if rule != nil {
				o.notifyScene(ctx, step.BKTenantID, step.AlertID, step.ActionID, "work_order_finish", *rule, alert, summary)
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusCompleted, now)
			return nextStatus, nil

		case "failed", "rejected", "cancelled":
			reason := firstNonEmpty(errMsg, "ticket execution "+norm)
			step.Status = StepStatusFailed
			step.ErrorMsg = reason
			step.NextPollAt = nil
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			disposal := AlertDisposal{
				Status:    DisposalStatusManual,
				Action:    ActionCreateTicket,
				PolicyID:  policyID,
				TicketID:  step.ExternalID,
				TicketURL: step.ExternalURL,
				UpdatedAt: now,
				Summary:   reason,
			}
			if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
				return "", err
			}
			if rule != nil {
				o.notifyScene(ctx, step.BKTenantID, step.AlertID, step.ActionID, "work_order_failure", *rule, alert, reason)
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusFailed, now)
			return DisposalStatusManual, nil
		}

	case string(ActionAutoHeal):
		switch norm {
		case "running":
			nextPoll := now.Add(o.healPollInterval)
			step.Status = StepStatusRunning
			step.NextPollAt = &nextPoll
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			return DisposalStatusHealing, nil

		case "succeeded":
			step.Status = StepStatusSucceeded
			step.NextPollAt = nil
			step.ErrorMsg = ""
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			nextStatus := DisposalStatusManual
			summary := "auto heal finished; switched to manual"
			if step.CloseOnFinish {
				if o.closer == nil {
					return "", fmt.Errorf("handle settler: close alert client is not configured")
				}
				if err := o.closer.CloseAlert(ctx, CloseAlertCommand{
					BKTenantID:   step.BKTenantID,
					AlertID:      step.AlertID,
					OperationID:  "heal_close:" + step.StepID,
					OperatorKind: "system",
					Reason:       "closed automatically on auto heal finish",
					CloseSource:  "heal_close",
				}); err != nil {
					return "", fmt.Errorf("close alert on heal finish: %w", err)
				}
				_ = o.store.CancelRemindersByAlert(ctx, step.BKTenantID, step.AlertID, nil, now)
				_ = o.store.CancelUpgradesByAlert(ctx, step.BKTenantID, step.AlertID, now)
				nextStatus = DisposalStatusHealClosed
				summary = "auto heal finished and alert closed"
			}
			disposal := AlertDisposal{
				Status:     nextStatus,
				Action:     ActionAutoHeal,
				PolicyID:   policyID,
				HealTaskID: step.ExternalID,
				UpdatedAt:  now,
				Summary:    summary,
			}
			if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
				return "", err
			}
			if rule != nil {
				o.notifyScene(ctx, step.BKTenantID, step.AlertID, step.ActionID, "self_heal_finish", *rule, alert, summary)
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusCompleted, now)
			return nextStatus, nil

		case "failed", "rejected", "cancelled":
			reason := firstNonEmpty(errMsg, "auto heal execution "+norm)
			// 仅明确业务失败消耗 retryTimes；仍有重试配额时回退至 approved 等待 HealingWorker 发起下一次尝试。
			if step.RetryCount < step.MaxRetries {
				step.RetryCount++
				step.ExternalID = ""
				step.Status = StepStatusApproved
				step.ErrorMsg = reason
				retryAt := now
				step.NextPollAt = &retryAt
				step.UpdatedAt = now
				if err := o.store.UpdateStepExecution(ctx, step); err != nil {
					return "", err
				}
				disposal := AlertDisposal{
					Status:    DisposalStatusHealing,
					Action:    ActionAutoHeal,
					PolicyID:  policyID,
					UpdatedAt: now,
					Summary:   fmt.Sprintf("auto heal retry %d/%d scheduled: %s", step.RetryCount, step.MaxRetries, reason),
				}
				_ = o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal)
				return DisposalStatusHealing, nil
			}

			step.Status = StepStatusFailed
			step.ErrorMsg = reason
			step.NextPollAt = nil
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			disposal := AlertDisposal{
				Status:     DisposalStatusHealFailed,
				Action:     ActionAutoHeal,
				PolicyID:   policyID,
				HealTaskID: step.ExternalID,
				UpdatedAt:  now,
				Summary:    reason,
			}
			if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
				return "", err
			}
			if rule != nil {
				o.notifyScene(ctx, step.BKTenantID, step.AlertID, step.ActionID, "self_heal_failure", *rule, alert, reason)
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusFailed, now)
			return DisposalStatusHealFailed, nil
		}
	}

	return currentDisposalStatus(alert), nil
}

func (o *Orchestrator) findWaitingApprovalStepLocked(ctx context.Context, tenantID, alertID string) (storage.StepExecutionRecord, bool, error) {
	steps, err := o.store.ListStepsByAlert(ctx, tenantID, alertID)
	if err != nil {
		return storage.StepExecutionRecord{}, false, err
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Status == StepStatusWaitingApproval {
			return steps[i], true, nil
		}
	}
	return storage.StepExecutionRecord{}, false, nil
}

func (o *Orchestrator) loadFrozenRuleLocked(ctx context.Context, tenantID, actionID string) (MatchedHandleRule, error) {
	dec, found, err := o.store.GetDecision(ctx, tenantID, actionID)
	if err != nil {
		return MatchedHandleRule{}, err
	}
	if !found {
		return MatchedHandleRule{}, ErrNotFound
	}
	var plan FrozenPlan
	if err := json.Unmarshal([]byte(dec.FrozenPlanJSON), &plan); err != nil {
		return MatchedHandleRule{}, fmt.Errorf("decode frozen plan: %w", err)
	}
	if plan.Rule == nil {
		return MatchedHandleRule{}, ErrNotFound
	}
	return *plan.Rule, nil
}

func (o *Orchestrator) notifyScene(ctx context.Context, tenantID, alertID, actionID, scene string, rule MatchedHandleRule, alert AlertView, remark string) {
	if len(rule.Notify.Scenes) > 0 && !containsString(rule.Notify.Scenes, scene) {
		return
	}
	recipients, _ := o.assignees.ResolveAssignees(ctx, tenantID, rule.Assignees, o.now())
	if len(recipients) == 0 && alert.Disposal != nil {
		recipients = alert.Disposal.Assignees
	}
	if len(recipients) == 0 && len(rule.Notify.Methods) > 0 {
		recipients = []string{"system"}
	}
	o.enqueueAndMaybeSend(ctx, tenantID, alertID, actionID, scene, 1, rule.Notify, recipients, alert, remark)
}

func (o *Orchestrator) enqueueAndMaybeSend(
	ctx context.Context,
	tenantID, alertID, actionID, scene string,
	round int,
	plan NotifyPlan,
	recipients []string,
	alert AlertView,
	remark string,
) {
	now := o.now()
	var messages []NotifyMessage

	for _, method := range plan.Methods {
		method = strings.TrimSpace(method)
		if method == "" {
			continue
		}
		for _, recipient := range recipients {
			recipient = strings.TrimSpace(recipient)
			if recipient == "" {
				continue
			}
			messages = append(messages, NotifyMessage{
				BKTenantID:  tenantID,
				AlertID:     alertID,
				ActionID:    actionID,
				DeliveryKey: BuildDeliveryKey(tenantID, alertID, actionID, scene, round, method, recipient),
				Scene:       scene,
				Round:       round,
				Channel:     method,
				Recipient:   recipient,
				Title:       alert.Title,
				Content:     alert.Content,
				Remark:      remark,
			})
		}
	}

	for _, robot := range plan.Robots {
		ch := strings.TrimSpace(robot.Channel)
		id := strings.TrimSpace(robot.RobotID)
		if ch == "" || id == "" {
			continue
		}
		messages = append(messages, NotifyMessage{
			BKTenantID:  tenantID,
			AlertID:     alertID,
			ActionID:    actionID,
			DeliveryKey: BuildDeliveryKey(tenantID, alertID, actionID, scene, round, ch, "robot:"+id),
			Scene:       scene,
			Round:       round,
			Channel:     ch,
			Recipient:   "robot:" + id,
			Title:       alert.Title,
			Content:     alert.Content,
			Remark:      remark,
			Metadata:    map[string]string{"at_type": robot.AtType},
		})
	}

	for _, msg := range messages {
		rawPayload, _ := json.Marshal(msg)
		rec, created, err := o.store.EnqueueNotification(ctx, storage.NotificationRecord{
			BKTenantID:  msg.BKTenantID,
			AlertID:     msg.AlertID,
			ActionID:    msg.ActionID,
			DeliveryKey: msg.DeliveryKey,
			Scene:       msg.Scene,
			Round:       msg.Round,
			Channel:     msg.Channel,
			Recipient:   msg.Recipient,
			PayloadJSON: string(rawPayload),
			Status:      NotificationStatusPending,
			MaxRetries:  o.notifyMaxRetries,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		if err != nil {
			o.logger.Warn("enqueue handle notification failed",
				"module", "handle",
				"operation", "enqueue_notification",
				"bk_tenant_id", tenantID,
				"alert_id", alertID,
				"error", err,
			)
			continue
		}
		if !created || o.disableImmediateNotify || o.notifier == nil {
			continue
		}
		o.deliverNotificationRecord(ctx, rec, msg, now)
	}
}

func (o *Orchestrator) deliverNotificationRecord(ctx context.Context, rec storage.NotificationRecord, msg NotifyMessage, now time.Time) {
	if err := o.notifier.Send(ctx, msg); err != nil {
		rec.RetryCount++
		rec.LastError = err.Error()
		rec.UpdatedAt = now
		if rec.RetryCount >= rec.MaxRetries {
			rec.Status = NotificationStatusExhausted
			rec.NextRetryAt = nil
		} else {
			rec.Status = NotificationStatusFailed
			nextRetry := now.Add(time.Duration(rec.RetryCount*15) * time.Second)
			rec.NextRetryAt = &nextRetry
		}
		_ = o.store.UpdateNotification(ctx, rec)
		return
	}
	sentAt := now
	rec.Status = NotificationStatusSent
	rec.LastError = ""
	rec.SentAt = &sentAt
	rec.NextRetryAt = nil
	rec.UpdatedAt = now
	_ = o.store.UpdateNotification(ctx, rec)
}

func buildAlertContext(alert AlertView) map[string]any {
	return map[string]any{
		"bk_tenant_id":  alert.BKTenantID,
		"alert_id":      alert.AlertID,
		"bk_biz_id":     alert.BKBizID,
		"space":         alert.Space,
		"severity":      alert.Severity,
		"title":         alert.Title,
		"object":        alert.Object,
		"model_id":      alert.ModelID,
		"model_inst_id": alert.ModelInstID,
		"source_name":   alert.SourceName,
	}
}

func normalizeExternalStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "succeeded", "success", "finished", "closed", "done", "completed":
		return "succeeded"
	case "failed", "failure", "error":
		return "failed"
	case "rejected":
		return "rejected"
	case "cancelled", "canceled", "revoked":
		return "cancelled"
	case "running", "pending", "processing", "accepted", "in_progress":
		return "running"
	default:
		return "unknown"
	}
}

func currentDisposalStatus(alert AlertView) DisposalStatus {
	if alert.Disposal != nil {
		return alert.Disposal.Status
	}
	return ""
}

func digestDispositionOperation(req DispositionOperationRequest) string {
	assignees := slices.Clone(req.Assignees)
	slices.Sort(assignees)
	raw := strings.Join([]string{
		req.BKTenantID,
		req.AlertID,
		req.OperationID,
		string(req.Action),
		strings.TrimSpace(req.Operator),
		strings.Join(assignees, ","),
		strings.TrimSpace(req.ApprovalRecordID),
		strings.TrimSpace(req.Reason),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isPermanentTriggerError(err error) bool {
	return errors.Is(err, ErrInvalidInput)
}
