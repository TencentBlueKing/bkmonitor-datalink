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

	"linkd/internal/domain"
	"linkd/internal/handle/storage"
	"linkd/internal/lifecycle"
	"linkd/internal/store"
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
	AlertLogAppender   func(context.Context, domain.AlertLog) (store.AppendAlertLogResult, error)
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
	appendAlertLog         func(context.Context, domain.AlertLog) (store.AppendAlertLogResult, error)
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
		appendAlertLog:         deps.AlertLogAppender,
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

	if req.NewNativeAlert && o.ownership.mode == OwnershipModeDual {
		// Only Lifecycle's creation event can establish a new native owner in dual mode.
		if _, err := o.ownership.BindOwner(ctx, req.BKTenantID, req.AlertID, OwnerLinkd); err != nil {
			return res, err
		}
	}
	if req.TriggerCause == TriggerCauseOwnerRegistration {
		return res, nil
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

	// A delayed activation can arrive after a manual operation from the owning process.
	if req.TriggerCause == TriggerCauseActivated && supersededActivation(alert.Disposal) {
		prior, found, err := o.store.GetDecision(ctx, req.BKTenantID, req.ActionID)
		if err != nil {
			return res, err
		}
		if !found || prior.Status == DecisionStatusFrozen {
			res.DisposalStatus = alert.Disposal.Status
			return res, nil
		}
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

func supersededActivation(disposal *AlertDisposal) bool {
	if disposal == nil {
		return false
	}
	if disposal.OperationID != "" {
		return true
	}
	switch disposal.Status {
	case DisposalStatusManual, DisposalStatusApproval, DisposalStatusTicket, DisposalStatusHealing, DisposalStatusHealFailed:
		return true
	default:
		return false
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
		EffectiveAt:  req.EvaluatedAt,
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
		recipients, _ := o.assignees.ResolveAssignees(ctx, req.BKTenantID, req.AlertID, rule.Assignees, now)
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
	assignees, err := o.assignees.ResolveAssignees(ctx, req.BKTenantID, req.AlertID, rule.Assignees, now)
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
	if err := o.guardWorkflowStart(ctx, req); err != nil {
		return currentDisposalStatus(alert), err
	}
	if o.executor == nil {
		return "", fmt.Errorf("handle orchestrator: action executor is not configured")
	}
	renderedParams, err := workflowParams(rule, alert)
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
	if !created && step.PendingOutcome != nil {
		return o.settleStepLocked(ctx, step, "", nil, "", alert, &rule)
	}
	if !created && step.Status != StepStatusCreating {
		switch step.Status {
		case StepStatusRunning:
			return o.publishRunningTicket(ctx, step, rule, alert, now)
		case StepStatusUnknown:
			return currentDisposalStatus(alert), ErrOperationPending
		default:
			return currentDisposalStatus(alert), nil
		}
	}
	return o.createTicketFromIntent(ctx, step, rule, alert)
}

func (o *Orchestrator) createTicketFromIntent(ctx context.Context, step storage.StepExecutionRecord, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	var renderedParams map[string]string
	if err := json.Unmarshal([]byte(step.ParamsJSON), &renderedParams); err != nil {
		return "", fmt.Errorf("decode frozen ticket parameters: %w", err)
	}
	resp, execErr := o.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:     step.BKTenantID,
		AlertID:        step.AlertID,
		ActionID:       step.ActionID,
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

	now := o.now()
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
		return o.publishRunningTicket(ctx, step, rule, alert, now)
	}

	// A definite rejection settles under the original step identity and remains recoverable until its outputs are written.
	if execErr == nil && resp.Outcome != OutcomeUnknown && (resp.Outcome == OutcomeRejected || resp.ExternalRef == nil || strings.TrimSpace(resp.ExternalRef.ExternalID) == "") {
		return o.settleStepLocked(ctx, step, "rejected", resp.AnalysisResult, resp.Reason, alert, &rule)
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

	status := DisposalStatusManual
	if rule.Plugin.Name == "kac_manual" {
		status = DisposalStatusTicket
	}
	disposal := AlertDisposal{
		Status:    status,
		Action:    ActionCreateTicket,
		PolicyID:  rule.PolicyID,
		Assignees: assigneesForWorkflow(alert, rule),
		UpdatedAt: now,
		Summary:   "ticket creation outcome unknown; pending lookup verification",
	}
	if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
		return "", err
	}
	_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
	if rule.Plugin.Name == "kac_manual" {
		return status, ErrOperationPending
	}
	return status, nil
}

func (o *Orchestrator) publishRunningTicket(ctx context.Context, step storage.StepExecutionRecord, rule MatchedHandleRule, alert AlertView, now time.Time) (DisposalStatus, error) {
	if step.ExternalID == "" {
		return currentDisposalStatus(alert), ErrOperationPending
	}
	current := alert.Disposal
	if current != nil && current.TicketID != step.ExternalID && current.OperationID != "" && current.OperationID != rule.WebOperationID && current.UpdatedAt.After(step.CreatedAt) {
		return current.Status, ErrInvalidStateTransition
	}
	if current == nil || current.TicketID != step.ExternalID || (rule.WebOperationID != "" && current.OperationID != rule.WebOperationID) {
		disposal := AlertDisposal{Status: DisposalStatusTicket, Action: ActionCreateTicket, PolicyID: rule.PolicyID, OperationID: rule.WebOperationID,
			TicketID: step.ExternalID, TicketURL: step.ExternalURL, Assignees: assigneesForWorkflow(alert, rule),
			UpdatedAt: now, Summary: "ticket created and in progress"}
		if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
			return "", err
		}
	}
	if err := o.appendTaskStarted(ctx, step); err != nil {
		return "", err
	}
	return DisposalStatusTicket, o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
}

func currentAssignees(alert AlertView) []string {
	if alert.Disposal == nil {
		return nil
	}
	return alert.Disposal.Assignees
}

func assigneesForWorkflow(alert AlertView, rule MatchedHandleRule) []string {
	if alert.Disposal != nil && len(alert.Disposal.Assignees) > 0 {
		return alert.Disposal.Assignees
	}
	return rule.Assignees.Users
}

func workflowParams(rule MatchedHandleRule, alert AlertView) (map[string]string, error) {
	if rule.Plugin.Name == "kac_manual" {
		return rule.Params, nil
	}
	return RenderParams(rule.Params, alert)
}

func (o *Orchestrator) executeAutoHealLocked(ctx context.Context, req TriggerRequest, rule MatchedHandleRule, alert AlertView) (DisposalStatus, error) {
	if err := o.guardWorkflowStart(ctx, req); err != nil {
		return currentDisposalStatus(alert), err
	}
	renderedParams, err := workflowParams(rule, alert)
	if err != nil {
		return "", err
	}
	paramsRaw, _ := json.Marshal(renderedParams)
	now := o.now()

	stepID := "heal:" + req.ActionID
	opID := "heal:" + req.ActionID

	if rule.NeedApproval {
		approvers, err := o.assignees.ResolveAssignees(ctx, req.BKTenantID, req.AlertID, rule.Approvers, now)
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

	step, created, err := o.store.CreateStepExecution(ctx, storage.StepExecutionRecord{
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
	if !created && step.Status != StepStatusApproved {
		return currentDisposalStatus(alert), ErrOperationPending
	}
	return o.startHealStepLocked(ctx, step, rule, alert)
}

func healAttemptOperationID(step storage.StepExecutionRecord) string {
	if step.RetryCount > 0 {
		return fmt.Sprintf("%s:retry:%d", step.OperationID, step.RetryCount)
	}
	return step.OperationID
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

	attemptOpID := healAttemptOperationID(step)

	resp, execErr := o.executor.Execute(ctx, ActionExecuteRequest{
		BKTenantID:    step.BKTenantID,
		AlertID:       step.AlertID,
		ActionID:      step.ActionID,
		StepID:        step.StepID,
		OperationID:   attemptOpID,
		PluginName:    step.PluginName,
		PluginVersion: step.PluginVersion,
		Operator:      step.ApprovalOperator,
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
		return o.publishRunningHeal(ctx, step, rule, alert, now)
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
	if err := o.store.UpdateStepExecution(ctx, step); err != nil {
		return "", err
	}
	disposal := AlertDisposal{
		Status:      DisposalStatusHealing,
		OperationID: firstNonEmpty(step.ApprovalOperationID, rule.WebOperationID),
		Action:      ActionAutoHeal,
		PolicyID:    rule.PolicyID,
		HealTaskID:  step.ExternalID,
		Assignees:   assigneesForWorkflow(alert, rule),
		UpdatedAt:   now,
		Summary:     "auto heal start status unknown; pending verification",
	}
	if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
		return "", err
	}
	_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
	if step.PluginName == "kac_manual" || step.ApprovalOperator != "" {
		return DisposalStatusHealing, ErrOperationPending
	}
	return DisposalStatusHealing, nil
}

func (o *Orchestrator) publishRunningHeal(ctx context.Context, step storage.StepExecutionRecord, rule MatchedHandleRule, alert AlertView, now time.Time) (DisposalStatus, error) {
	operationID := firstNonEmpty(step.ApprovalOperationID, rule.WebOperationID)
	if alert.Disposal != nil && alert.Disposal.OperationID != "" && operationID != alert.Disposal.OperationID &&
		alert.Disposal.UpdatedAt.After(step.CreatedAt) {
		return alert.Disposal.Status, ErrOperationConflict
	}
	if alert.Disposal == nil || alert.Disposal.HealTaskID != step.ExternalID || (operationID != "" && alert.Disposal.OperationID != operationID) {
		disposal := AlertDisposal{
			Status: DisposalStatusHealing, Action: ActionAutoHeal, PolicyID: rule.PolicyID,
			HealTaskID: step.ExternalID, HealTaskURL: step.ExternalURL, OperationID: operationID,
			Assignees: assigneesForWorkflow(alert, rule), UpdatedAt: now, Summary: "auto heal running",
		}
		if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
			return "", err
		}
	}
	if err := o.appendTaskStarted(ctx, step); err != nil {
		return "", err
	}
	return DisposalStatusHealing, o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusRunning, now)
}

// ApplyDispositionOperation 处理人工处置操作（claim / respond / manual_dispatch / approve / reject / manual_close）。
// 严格执行 (bk_tenant_id, alert_id, operation_id) 幂等去重与同键异参冲突检测。
func (o *Orchestrator) ApplyDispositionOperation(ctx context.Context, req DispositionOperationRequest) (result DispositionOperationResponse, resultErr error) {
	if strings.TrimSpace(req.BKTenantID) == "" || strings.TrimSpace(req.AlertID) == "" || strings.TrimSpace(req.OperationID) == "" || req.Action == "" {
		return DispositionOperationResponse{}, fmt.Errorf("%w: bk_tenant_id, alert_id, operation_id and action are required", ErrInvalidInput)
	}
	switch req.Action {
	case ManualActionClaim, ManualActionRespond, ManualActionManualDispatch, ManualActionApprove, ManualActionReject,
		ManualActionManualClose, ManualActionManualTicket, ManualActionManualHeal, ManualActionShieldNotify, ManualActionOnlyResponse:
	default:
		return DispositionOperationResponse{}, fmt.Errorf("%w: unsupported manual action %q", ErrInvalidInput, req.Action)
	}
	if req.Action == ManualActionManualDispatch && len(req.Assignees) == 0 {
		return DispositionOperationResponse{}, fmt.Errorf("%w: manual_dispatch requires non-empty assignees", ErrInvalidInput)
	}
	if req.Action == ManualActionManualTicket && (req.TicketSystemID == "" || req.TicketFlowID == "") {
		return DispositionOperationResponse{}, fmt.Errorf("%w: manual_ticket requires a ticket system and flow", ErrInvalidInput)
	}
	if req.Action == ManualActionManualHeal && (req.HealFlowID == "" || req.RetryTimes < 0) {
		return DispositionOperationResponse{}, fmt.Errorf("%w: manual_heal requires a heal flow and non-negative retry count", ErrInvalidInput)
	}

	lease, err := o.leases.Acquire(ctx, req.BKTenantID, req.AlertID, o.leaseTTL)
	if err != nil {
		return DispositionOperationResponse{}, err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()

	shouldHandle, _, err := o.ownership.ShouldHandle(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return DispositionOperationResponse{}, err
	}
	if !shouldHandle {
		return DispositionOperationResponse{}, fmt.Errorf("%w: alert is owned by KAC", ErrOperationConflict)
	}

	// 幂等操作去重：同键同参直接返回幂等成功，同键异参返回冲突。
	digest := digestDispositionOperation(req)
	receipt, created, err := o.store.RecordReceipt(ctx, storage.OperationReceiptRecord{
		BKTenantID:    req.BKTenantID,
		Scope:         "manual_op",
		ReceiptKey:    req.AlertID + ":" + req.OperationID,
		RequestDigest: digest,
		CreatedAt:     o.now().Truncate(time.Millisecond),
	})
	if err != nil {
		return DispositionOperationResponse{}, err
	}
	if !created && receipt.RequestDigest != digest {
		return DispositionOperationResponse{}, ErrOperationConflict
	}
	if receipt.ResultJSON != "" {
		var response DispositionOperationResponse
		if err := json.Unmarshal([]byte(receipt.ResultJSON), &response); err != nil {
			return DispositionOperationResponse{}, fmt.Errorf("decode disposition receipt: %w", err)
		}
		response.Idempotent = true
		if response.Confirmed {
			return response, nil
		}
		// The disposition already happened. Reconcile only its original immutable outputs.
		if err := o.completeManualOutputs(ctx, req, receipt, response); err != nil {
			return DispositionOperationResponse{}, err
		}
		response.Confirmed = true
		return response, o.completeReceipt(ctx, receipt, response)
	}
	defer func() {
		if resultErr != nil || !result.OK {
			return
		}
		resultErr = o.completeReceipt(ctx, receipt, result)
		if resultErr != nil {
			return
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			resultErr = err
			return
		}
		receipt.ResultJSON = string(encoded)
		if resultErr = o.completeManualOutputs(ctx, req, receipt, result); resultErr == nil {
			result.Confirmed = true
			resultErr = o.completeReceipt(ctx, receipt, result)
		}
	}()

	alert, err := o.alerts.GetAlertView(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return DispositionOperationResponse{}, fmt.Errorf("read alert view: %w", err)
	}
	if req.Action == ManualActionApprove {
		res, found, err := o.confirmStartedApproval(ctx, req, alert)
		if err != nil || found {
			return res, err
		}
	}
	if req.Action == ManualActionManualTicket || req.Action == ManualActionManualHeal {
		response, found, err := o.resumeManualWorkflow(ctx, req, alert, digest)
		if err != nil || found {
			return response, err
		}
	}
	if req.ConfirmedOnly {
		return DispositionOperationResponse{}, ErrOperationPending
	}
	if req.Action == ManualActionShieldNotify {
		if alert.LastShieldOperationID != req.OperationID {
			return DispositionOperationResponse{}, ErrOperationConflict
		}
		return dispositionResponse(req, AlertDisposal{Status: currentDisposalStatus(alert), Assignees: currentAssignees(alert)}), nil
	}
	isOriginalClose := req.Action == ManualActionManualClose && alert.EndOperationID == "manual_close:"+req.OperationID
	if !isOriginalClose && (alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal())) {
		return DispositionOperationResponse{}, ErrAlertAlreadyClosed
	}

	if req.Action != ManualActionManualClose {
		steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		for _, step := range steps {
			if step.PendingOutcome == nil {
				continue
			}
			var outcome stepOutcome
			if err := json.Unmarshal([]byte(*step.PendingOutcome), &outcome); err != nil {
				return DispositionOperationResponse{}, err
			}
			if !outcome.Projected {
				return DispositionOperationResponse{}, ErrOperationPending
			}
		}
	}

	now := receipt.CreatedAt
	if !req.OccurredAt.IsZero() {
		now = req.OccurredAt.UTC().Truncate(time.Millisecond)
	}

	current := AlertDisposal{Status: DisposalStatusUnassigned}
	if alert.Disposal != nil {
		current = *alert.Disposal
		current.Assignees = slices.Clone(alert.Disposal.Assignees)
	}

	if current.OperationID == req.OperationID && !isOriginalClose && req.Action != ManualActionManualTicket && req.Action != ManualActionManualHeal {
		return dispositionResponse(req, current), nil
	}
	if req.RequireCurrentAssignee && !isOriginalClose && !containsString(current.Assignees, req.Operator) {
		return DispositionOperationResponse{}, ErrForbidden
	}
	if req.RequireUnassigned && current.Status != DisposalStatusUnassigned {
		return DispositionOperationResponse{}, ErrForbidden
	}
	current.OperationID = req.OperationID

	action := req.Action
	if action == ManualActionOnlyResponse {
		action = ManualActionRespond
		if current.Status == DisposalStatusHealFailed || current.Status == DisposalStatusUnassigned {
			action = ManualActionClaim
		}
	}
	switch action {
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
		if current.Status != DisposalStatusUnassigned && current.Status != DisposalStatusWaiting && current.Status != DisposalStatusManual && current.Status != DisposalStatusHealFailed && current.Status != DisposalStatusApproval {
			return DispositionOperationResponse{}, fmt.Errorf("%w: cannot manual_dispatch alert from %q", ErrInvalidStateTransition, current.Status)
		}
		if current.Status == DisposalStatusApproval {
			if _, err := o.settleApprovalStepLocked(ctx, req, current.ApprovalRecordID, StepStatusCancelled, "approval superseded by manual dispatch", now); err != nil {
				return DispositionOperationResponse{}, err
			}
			current.ApprovalRecordID = ""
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
			steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
			if err != nil {
				return DispositionOperationResponse{}, err
			}
			for _, step := range steps {
				if step.ApprovalOperationID != req.OperationID {
					continue
				}
				if step.Status == StepStatusRunning || step.Status == StepStatusSucceeded {
					return dispositionResponse(req, current), nil
				}
				return DispositionOperationResponse{}, ErrOperationPending
			}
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
		step.ApprovalOperator = req.Operator
		step.ApprovalOperationID = req.OperationID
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
		if _, err := o.settleApprovalStepLocked(ctx, req, current.ApprovalRecordID, StepStatusRejected, firstNonEmpty(req.Reason, "approval rejected by "+req.Operator), now); err != nil {
			return DispositionOperationResponse{}, err
		}
		current.ApprovalRecordID = ""
		current.Status = DisposalStatusManual
		current.Responder = strings.TrimSpace(req.Operator)
		current.UpdatedAt = now
		current.Summary = firstNonEmpty(req.Reason, "approval rejected; switched to manual")
		if err := o.updater.UpdateAlertDisposal(ctx, req.BKTenantID, req.AlertID, current); err != nil {
			return DispositionOperationResponse{}, err
		}

	case ManualActionManualTicket, ManualActionManualHeal:
		if current.Status != DisposalStatusUnassigned && current.Status != DisposalStatusWaiting && current.Status != DisposalStatusManual && current.Status != DisposalStatusHealFailed {
			return DispositionOperationResponse{}, fmt.Errorf("%w: alert already has an active execution", ErrInvalidStateTransition)
		}
		status, err := o.startManualWorkflow(ctx, req, alert, digest, now)
		if err != nil {
			return DispositionOperationResponse{}, err
		}
		current.Status = status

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
			EffectiveAt:  now,
		}); err != nil {
			return DispositionOperationResponse{}, fmt.Errorf("manual close alert: %w", err)
		}
		if err := o.store.CancelRemindersByAlert(ctx, req.BKTenantID, req.AlertID, nil, now); err != nil {
			return DispositionOperationResponse{}, err
		}
		if err := o.store.CancelUpgradesByAlert(ctx, req.BKTenantID, req.AlertID, now); err != nil {
			return DispositionOperationResponse{}, err
		}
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

	return dispositionResponse(req, current), nil
}

func dispositionResponse(req DispositionOperationRequest, current AlertDisposal) DispositionOperationResponse {
	return DispositionOperationResponse{
		OK:             true,
		AlertID:        req.AlertID,
		OperationID:    req.OperationID,
		DisposalStatus: current.Status,
		Assignees:      current.Assignees,
		HealTaskID:     current.HealTaskID,
	}
}

func (o *Orchestrator) confirmStartedApproval(ctx context.Context, req DispositionOperationRequest, alert AlertView) (DispositionOperationResponse, bool, error) {
	steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return DispositionOperationResponse{}, false, err
	}
	for _, step := range steps {
		if step.ApprovalOperationID != req.OperationID || step.ApprovalOperator != req.Operator ||
			(req.ApprovalRecordID != "" && step.ApprovalRecordID != req.ApprovalRecordID) {
			continue
		}
		if step.ExternalID == "" || (step.Status != StepStatusRunning && step.Status != StepStatusSucceeded && step.Status != StepStatusFailed) {
			return DispositionOperationResponse{}, true, ErrOperationPending
		}
		if step.Status == StepStatusRunning && (alert.Disposal == nil || alert.Disposal.HealTaskID != step.ExternalID) {
			return DispositionOperationResponse{}, true, ErrOperationPending
		}
		return dispositionResponse(req, AlertDisposal{Status: currentDisposalStatus(alert),
			Assignees: currentAssignees(alert), HealTaskID: step.ExternalID}), true, nil
	}
	return DispositionOperationResponse{}, false, nil
}

func (o *Orchestrator) completeManualOutputs(ctx context.Context, req DispositionOperationRequest, receipt storage.OperationReceiptRecord, result DispositionOperationResponse) error {
	if err := o.appendManualFact(ctx, req, receipt, result); err != nil {
		return err
	}
	if req.NeedNotify == nil || !*req.NeedNotify {
		return nil
	}
	logID := manualFactID(req.BKTenantID, receipt.ReceiptKey)
	switch req.Action {
	case ManualActionManualClose:
		logID = lifecycle.CloseAlertLogID(req.BKTenantID, req.AlertID, "manual_close:"+req.OperationID)
	case ManualActionShieldNotify:
		logID = lifecycle.ManualShieldLogID(req.BKTenantID, req.AlertID, req.OperationID)
	}
	for _, recipient := range req.NotifyRecipients {
		if recipient.Username == "" || recipient.Channel == "" || recipient.Username == req.Operator {
			continue
		}
		msg := NotifyMessage{
			BKTenantID: req.BKTenantID, AlertID: req.AlertID, ActionID: req.OperationID,
			DeliveryKey: BuildDeliveryKey(req.BKTenantID, req.AlertID, req.OperationID, string(req.Action), 1, recipient.Channel, recipient.Username),
			Scene:       string(req.Action), Round: 1, Channel: recipient.Channel, Recipient: recipient.Username,
			Content: req.Reason, Remark: req.Reason, Metadata: map[string]string{"operator": req.Operator, "log_id": logID},
		}
		payload, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, _, err = o.store.EnqueueNotification(ctx, storage.NotificationRecord{
			BKTenantID: msg.BKTenantID, AlertID: msg.AlertID, ActionID: msg.ActionID,
			DeliveryKey: msg.DeliveryKey, Scene: msg.Scene, Round: msg.Round, Channel: msg.Channel,
			Recipient: msg.Recipient, PayloadJSON: string(payload), Status: NotificationStatusPending,
			MaxRetries: o.notifyMaxRetries, CreatedAt: receipt.CreatedAt, UpdatedAt: receipt.CreatedAt,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) appendManualFact(ctx context.Context, req DispositionOperationRequest, receipt storage.OperationReceiptRecord, result DispositionOperationResponse) error {
	if o.appendAlertLog == nil {
		return nil
	}
	var kind domain.OperationKind
	var contentKey string
	params := map[string]any{"username": req.Operator, "remark": req.Reason}
	switch req.Action {
	case ManualActionClaim, ManualActionRespond, ManualActionOnlyResponse:
		kind, contentKey = domain.OperationKindKACResponse, "only_response.v1"
	case ManualActionManualDispatch:
		kind, contentKey = domain.OperationKindKACDispatched, "manual_dispatch.v1"
	case ManualActionApprove:
		kind, contentKey = domain.OperationKindKACApproval, "approval_success.v1"
		delete(params, "remark")
	case ManualActionReject:
		kind, contentKey = domain.OperationKindKACApproval, "approval_failure.v1"
		delete(params, "remark")
	case ManualActionManualTicket:
		kind, contentKey = domain.OperationKindKACAutoOrdering, "manual_auto_order.v1"
	case ManualActionManualHeal:
		kind, contentKey = domain.OperationKindKACAutoExecuting, "manual_auto_execute.v1"
	default:
		return nil // Lifecycle records the close itself.
	}
	content, err := json.Marshal(params)
	if err != nil {
		return err
	}
	key, _ := json.Marshal(contentKey)
	operation, _ := json.Marshal(req.OperationID)
	assignees, _ := json.Marshal(result.Assignees)
	_, err = o.appendAlertLog(ctx, domain.AlertLog{
		LogID: manualFactID(req.BKTenantID, receipt.ReceiptKey), BKTenantID: req.BKTenantID, AlertID: req.AlertID,
		CreatedTime: receipt.CreatedAt, OperationKind: kind, OperatorKind: domain.OperatorKindUser,
		Params: domain.JSONObject{"content_key": key, "content_params": content, "operation_id": operation, "assignees": assignees},
	})
	return err
}

func manualFactID(tenantID, receiptKey string) string {
	id := sha256.Sum256([]byte(tenantID + "\x00" + receiptKey))
	return hex.EncodeToString(id[:])
}

func (o *Orchestrator) appendTaskStarted(ctx context.Context, step storage.StepExecutionRecord) error {
	if o.appendAlertLog == nil || step.ExternalID == "" {
		return nil
	}
	kind := domain.OperationKindKACAutoOrdering
	key := "auto_order_task_started.v1"
	params := map[string]string{"order_task_id": step.ExternalID, "order_url": step.ExternalURL}
	if step.ActionType == string(ActionAutoHeal) {
		kind, key = domain.OperationKindKACAutoExecuting, "auto_execute_task_started.v1"
		if step.RetryCount > 0 {
			kind, key = domain.OperationKindKACAutoExecutingRetry, "auto_execute_task_retry.v1"
		}
		params = map[string]string{"task_id": step.ExternalID, "task_url": step.ExternalURL}
	}
	keyJSON, _ := json.Marshal(key)
	paramsJSON, _ := json.Marshal(params)
	id := sha256.Sum256([]byte(step.BKTenantID + "\x00" + healAttemptOperationID(step) + "\x00started"))
	_, err := o.appendAlertLog(ctx, domain.AlertLog{
		LogID: hex.EncodeToString(id[:]), BKTenantID: step.BKTenantID, AlertID: step.AlertID,
		CreatedTime: step.CreatedAt, OperationKind: kind, OperatorKind: domain.OperatorKindSystem,
		Params: domain.JSONObject{"content_key": keyJSON, "content_params": paramsJSON},
	})
	return err
}

func (o *Orchestrator) resumeManualWorkflow(ctx context.Context, req DispositionOperationRequest, alert AlertView, digest string) (DispositionOperationResponse, bool, error) {
	prefix := "ticket:manual:"
	if req.Action == ManualActionManualHeal {
		prefix = "heal:manual:"
	}
	step, found, err := o.store.GetStepExecution(ctx, req.BKTenantID, prefix+digest)
	if err != nil || !found {
		return DispositionOperationResponse{}, found, err
	}
	if step.PendingOutcome != nil {
		return DispositionOperationResponse{}, true, ErrOperationPending
	}
	current := AlertDisposal{Status: currentDisposalStatus(alert), Assignees: currentAssignees(alert), HealTaskID: step.ExternalID}
	if req.Action == ManualActionManualTicket {
		current.HealTaskID = ""
	}
	switch step.Status {
	case StepStatusSucceeded, StepStatusFailed, StepStatusRejected, StepStatusCancelled:
		return dispositionResponse(req, current), true, nil
	case StepStatusRunning:
		if step.ExternalID == "" {
			return DispositionOperationResponse{}, true, ErrOperationPending
		}
		if !alert.IsLifecycleTerminal() {
			rule, err := o.loadFrozenRuleLocked(ctx, step.BKTenantID, step.ActionID)
			if err != nil {
				return DispositionOperationResponse{}, true, err
			}
			if req.Action == ManualActionManualHeal {
				current.Status, err = o.publishRunningHeal(ctx, step, rule, alert, o.now())
			} else {
				current.Status, err = o.publishRunningTicket(ctx, step, rule, alert, o.now())
			}
			if err != nil {
				return DispositionOperationResponse{}, true, err
			}
		} else if err := o.appendTaskStarted(ctx, step); err != nil {
			return DispositionOperationResponse{}, true, err
		}
		return dispositionResponse(req, current), true, nil
	default:
		// Only reconciliation workers may advance an unconfirmed durable intent.
		return DispositionOperationResponse{}, true, ErrOperationPending
	}
}

func (o *Orchestrator) guardWorkflowStart(ctx context.Context, req TriggerRequest) error {
	steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if step.ActionID == req.ActionID || (step.ActionType != string(ActionAutoHeal) && step.ActionType != string(ActionCreateTicket)) {
			continue
		}
		switch step.Status {
		case StepStatusSucceeded, StepStatusFailed, StepStatusRejected, StepStatusCancelled:
		default:
			return ErrOperationPending
		}
	}
	return nil
}

func (o *Orchestrator) startManualWorkflow(ctx context.Context, req DispositionOperationRequest, alert AlertView, digest string, now time.Time) (DisposalStatus, error) {
	params := make(map[string]string, len(req.ExecParams))
	for key, value := range req.ExecParams {
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", fmt.Errorf("%w: invalid execution parameter", ErrInvalidInput)
		}
		params[key] = string(encoded)
	}
	rule := MatchedHandleRule{
		Action: ActionCreateTicket, TicketSystemID: req.TicketSystemID, TicketFlowID: req.TicketFlowID,
		Plugin: PluginRef{Name: "kac_manual"}, ReadTicketClosePolicy: true, Params: params, WebOperationID: req.OperationID,
		Assignees: AssigneeSelector{Users: []string{req.Operator}},
	}
	if req.NeedNotify != nil && *req.NeedNotify {
		rule.WebNotifyRecipients = req.NotifyRecipients
	}
	if req.Action == ManualActionManualHeal {
		rule.Action, rule.HealFlowID = ActionAutoHeal, req.HealFlowID
		rule.RetryTimes, rule.CloseAlertOnFinish, rule.ReadTicketClosePolicy = req.RetryTimes, req.CloseAfterHealing, false
	}
	plan, err := json.Marshal(FrozenPlan{Matched: true, Rule: &rule, EvaluatedAt: now})
	if err != nil {
		return "", err
	}
	actionID := "manual:" + digest
	_, created, err := o.store.FreezeDecision(ctx, storage.ExecuteDecisionRecord{
		BKTenantID: req.BKTenantID, AlertID: req.AlertID, ActionID: actionID, Action: string(rule.Action),
		Matched: true, Status: DecisionStatusFrozen, FrozenPlanJSON: string(plan), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return "", err
	}
	if !created {
		decisionRule, err := o.loadFrozenRuleLocked(ctx, req.BKTenantID, actionID)
		if err != nil {
			return "", err
		}
		rule = decisionRule
	}
	trigger := TriggerRequest{BKTenantID: req.BKTenantID, AlertID: req.AlertID, ActionID: actionID, EvaluatedAt: now}
	if req.Action == ManualActionManualTicket {
		return o.executeCreateTicketLocked(ctx, trigger, rule, alert)
	}
	return o.executeAutoHealLocked(ctx, trigger, rule, alert)
}

func (o *Orchestrator) completeReceipt(ctx context.Context, receipt storage.OperationReceiptRecord, response any) error {
	payload, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("encode handle receipt: %w", err)
	}
	return o.store.CompleteReceipt(ctx, receipt, string(payload))
}

var ErrOperationPending = errors.New("handle operation is awaiting confirmation")

// HandleCallback 接收外部工单或自愈系统的归一化回调并驱动统一结算器 ExecutionSettler。
func (o *Orchestrator) HandleCallback(ctx context.Context, evt CallbackEvent) (response CallbackResponse, resultErr error) {
	if strings.TrimSpace(evt.BKTenantID) == "" || strings.TrimSpace(evt.Provider) == "" || strings.TrimSpace(evt.EventID) == "" || strings.TrimSpace(evt.Status) == "" {
		return CallbackResponse{}, fmt.Errorf("%w: bk_tenant_id, provider, event_id and status are required", ErrInvalidInput)
	}
	if strings.TrimSpace(evt.ExternalID) == "" && strings.TrimSpace(evt.OperationID) == "" {
		return CallbackResponse{}, fmt.Errorf("%w: external_id or operation_id is required", ErrInvalidInput)
	}

	payload, err := json.Marshal(evt)
	if err != nil {
		return CallbackResponse{}, fmt.Errorf("%w: encode callback: %w", ErrInvalidInput, err)
	}
	digest := sha256.Sum256(payload)
	key := sha256.Sum256([]byte(evt.Provider + "\x00" + evt.EventID))
	receipt, _, err := o.store.RecordReceipt(ctx, storage.OperationReceiptRecord{
		BKTenantID:    evt.BKTenantID,
		Scope:         "callback_event",
		ReceiptKey:    hex.EncodeToString(key[:]),
		RequestDigest: hex.EncodeToString(digest[:]),
		RequestJSON:   string(payload),
		CreatedAt:     o.now(),
	})
	if err != nil {
		return CallbackResponse{}, err
	}
	if receipt.RequestDigest != hex.EncodeToString(digest[:]) {
		return CallbackResponse{}, ErrOperationConflict
	}
	if receipt.ResultJSON != "" {
		if err := json.Unmarshal([]byte(receipt.ResultJSON), &response); err != nil {
			return CallbackResponse{}, fmt.Errorf("decode callback receipt: %w", err)
		}
		response.Duplicate = true
		return response, nil
	}

	response, resultErr = o.settleCallback(ctx, evt, receipt)
	if errors.Is(resultErr, errCallbackAwaitingStep) || errors.Is(resultErr, ErrLeaseBusy) {
		return CallbackResponse{OK: true, Pending: true}, nil
	}
	return response, resultErr
}

var errCallbackAwaitingStep = errors.New("callback is waiting for its execution step")

func (o *Orchestrator) settleCallback(ctx context.Context, evt CallbackEvent, receipt storage.OperationReceiptRecord) (response CallbackResponse, resultErr error) {
	var (
		step  storage.StepExecutionRecord
		found bool
		err   error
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
		return CallbackResponse{}, errCallbackAwaitingStep
	}

	lease, err := o.leases.Acquire(ctx, step.BKTenantID, step.AlertID, o.leaseTTL)
	if err != nil {
		return CallbackResponse{}, err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()
	defer func() {
		if resultErr == nil && response.OK {
			resultErr = o.completeReceipt(ctx, receipt, response)
		}
	}()

	// 在租约内重新加载最新步骤与告警视图，避免与轮询 Worker 竞态。
	step, found, err = o.store.GetStepExecution(ctx, step.BKTenantID, step.StepID)
	if err != nil || !found {
		return CallbackResponse{}, fmt.Errorf("%w: step disappeared", ErrNotFound)
	}
	if (evt.OperationID != "" && step.OperationID != evt.OperationID) ||
		(step.ExternalID != "" && evt.ExternalID != "" && step.ExternalID != evt.ExternalID) ||
		(step.ExternalProvider != "" && step.ExternalProvider != evt.Provider) {
		return CallbackResponse{OK: true, Ignored: true, StepID: step.StepID}, nil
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
	rule, err := o.loadFrozenRuleLocked(ctx, step.BKTenantID, step.ActionID)
	if err != nil {
		return CallbackResponse{}, err
	}
	status, err := o.settleStepLocked(ctx, step, evt.Status, evt.Result, evt.ErrorMsg, alert, &rule)
	if err != nil {
		return CallbackResponse{}, err
	}
	return CallbackResponse{
		OK:             true,
		Ignored:        alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal()),
		StepID:         step.StepID,
		DisposalStatus: status,
	}, nil
}

type stepOutcome struct {
	Status        string           `json:"status"`
	Reason        string           `json:"reason,omitempty"`
	At            time.Time        `json:"at"`
	Projected     bool             `json:"projected,omitempty"`
	Notifications *[]NotifyMessage `json:"notifications,omitempty"`
}

func (o *Orchestrator) appendStepOutcome(ctx context.Context, step storage.StepExecutionRecord, outcome stepOutcome) error {
	if o.appendAlertLog == nil {
		return nil
	}
	kind, key := domain.OperationKindKACAutoOrderingFinish, "auto_order_result.v1"
	heal := step.ActionType == string(ActionAutoHeal)
	if heal {
		kind, key = domain.OperationKindKACAutoExecutingSuccess, "auto_execute_result.v1"
	}
	params := map[string]any{}
	if outcome.Status != "succeeded" {
		kind, key = domain.OperationKindKACAutoOrderingFailure, "auto_order_failure_detail.v1"
		if heal {
			kind, key = domain.OperationKindKACAutoExecutingFailure, "auto_execute_failure.v1"
		}
		params["failure_reason"] = map[string]any{"reason_key": "external_text.v1", "reason_params": map[string]string{"text": outcome.Reason}}
	}
	keyJSON, _ := json.Marshal(key)
	paramsJSON, _ := json.Marshal(params)
	reference, _ := json.Marshal(map[string]string{"external_id": step.ExternalID, "external_url": step.ExternalURL})
	id := sha256.Sum256([]byte(step.BKTenantID + "\x00" + healAttemptOperationID(step) + "\x00outcome"))
	_, err := o.appendAlertLog(ctx, domain.AlertLog{
		LogID: hex.EncodeToString(id[:]), BKTenantID: step.BKTenantID, AlertID: step.AlertID,
		CreatedTime: outcome.At, OperationKind: kind, OperatorKind: domain.OperatorKindSystem,
		Params: domain.JSONObject{"content_key": keyJSON, "content_params": paramsJSON, "external_ref": reference},
	})
	return err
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
	var projected bool
	if step.PendingOutcome != nil {
		var stored stepOutcome
		if err := json.Unmarshal([]byte(*step.PendingOutcome), &stored); err != nil {
			return "", err
		}
		rawStatus, errMsg, projected = stored.Status, stored.Reason, stored.Projected
	}
	norm := normalizeExternalStatus(rawStatus)
	now := o.now()
	if len(result) > 0 && step.PendingOutcome == nil {
		if b, err := json.Marshal(result); err == nil {
			step.ResultJSON = string(b)
		}
	}
	if norm == "succeeded" || norm == "failed" || norm == "rejected" || norm == "cancelled" {
		outcome := stepOutcome{Status: norm, At: now.Truncate(time.Millisecond)}
		if norm != "succeeded" {
			outcome.Reason = firstNonEmpty(errMsg, step.ActionType+" execution "+norm)
		}
		if step.PendingOutcome != nil {
			if err := json.Unmarshal([]byte(*step.PendingOutcome), &outcome); err != nil {
				return "", err
			}
		} else {
			wire, err := json.Marshal(outcome)
			if err != nil {
				return "", err
			}
			data := string(wire)
			step.PendingOutcome = &data
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
		}
		if err := o.appendStepOutcome(ctx, step, outcome); err != nil {
			return "", err
		}
		now, errMsg = outcome.At, outcome.Reason
		// Clear the pending outcome only on the write that advances the step.
	}
	settlingOriginalClose := alert.EndOperationID != "" && ((step.HealCompletionAt != nil && alert.EndOperationID == "heal_close:"+step.StepID) || (step.TicketCompletionAt != nil && alert.EndOperationID == "ticket_close:"+step.StepID))
	if !projected && !settlingOriginalClose && (alert.IsLifecycleTerminal() || (alert.Disposal != nil && alert.Disposal.Status.IsTerminal())) {
		// External results remain useful after recovery or closure, but cannot change the Lifecycle decision.
		switch norm {
		case "succeeded":
			step.Status, step.ErrorMsg, step.NextPollAt, step.PendingOutcome = StepStatusSucceeded, "", nil, nil
		case "failed", "rejected", "cancelled":
			step.Status, step.ErrorMsg, step.NextPollAt, step.PendingOutcome = StepStatusFailed, errMsg, nil, nil
		default:
			interval := o.ticketPollInterval
			if step.ActionType == string(ActionAutoHeal) {
				interval = o.healPollInterval
			}
			next := now.Add(interval)
			step.NextPollAt = &next
		}
		step.UpdatedAt = now
		return currentDisposalStatus(alert), o.store.UpdateStepExecution(ctx, step)
	}

	policyID, webOperationID := "", step.ApprovalOperationID
	if rule != nil {
		policyID = rule.PolicyID
		webOperationID = firstNonEmpty(webOperationID, rule.WebOperationID)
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
			if step.TicketCompletionAt == nil {
				if rule != nil && rule.ReadTicketClosePolicy {
					if o.executor == nil {
						return "", fmt.Errorf("ticket completion policy executor is not configured")
					}
					policy, err := o.executor.Execute(ctx, ActionExecuteRequest{
						BKTenantID: step.BKTenantID, AlertID: step.AlertID, ActionID: step.ActionID, StepID: step.StepID,
						OperationID: step.OperationID, Capability: CapabilityTicketClosePolicy, TicketSystemID: rule.TicketSystemID,
					})
					closeOnFinish, ok := policy.AnalysisResult["close_on_finish"].(bool)
					if err != nil || policy.Outcome != OutcomeSucceeded || !ok {
						return "", fmt.Errorf("could not resolve current ticket completion policy")
					}
					step.CloseOnFinish = closeOnFinish
				}
				step.TicketCompletionAt = &now
				if err := o.store.UpdateStepExecution(ctx, step); err != nil {
					return "", err
				}
			}
			nextStatus := DisposalStatusManual
			summary := "ticket finished; switched to manual"
			if step.CloseOnFinish {
				if !projected {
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
						EffectiveAt:  *step.TicketCompletionAt,
					}); err != nil {
						return "", fmt.Errorf("close alert on ticket finish: %w", err)
					}
					_ = o.store.CancelRemindersByAlert(ctx, step.BKTenantID, step.AlertID, nil, now)
					_ = o.store.CancelUpgradesByAlert(ctx, step.BKTenantID, step.AlertID, now)
				}
				nextStatus = DisposalStatusTicketClosed
				summary = "ticket finished and alert closed"
			}
			disposal := AlertDisposal{
				Status:      nextStatus,
				OperationID: webOperationID,
				Action:      ActionCreateTicket,
				PolicyID:    policyID,
				TicketID:    step.ExternalID,
				TicketURL:   step.ExternalURL,
				Assignees:   currentAssignees(alert),
				UpdatedAt:   now,
				Summary:     summary,
			}
			if err := o.projectSettledStep(ctx, &step, disposal); err != nil {
				return "", err
			}
			if err := o.persistStepNotifications(ctx, &step, rule, alert, "work_order_finish", summary); err != nil {
				return "", err
			}
			step.Status = StepStatusSucceeded
			step.PendingOutcome = nil
			step.NextPollAt = nil
			step.ErrorMsg = ""
			step.UpdatedAt = now
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusCompleted, now)
			return nextStatus, nil

		case "failed", "rejected", "cancelled":
			reason := firstNonEmpty(errMsg, "ticket execution "+norm)
			disposal := AlertDisposal{
				Status:      DisposalStatusManual,
				OperationID: webOperationID,
				Action:      ActionCreateTicket,
				PolicyID:    policyID,
				TicketID:    step.ExternalID,
				TicketURL:   step.ExternalURL,
				Assignees:   currentAssignees(alert),
				UpdatedAt:   now,
				Summary:     reason,
			}
			if err := o.projectSettledStep(ctx, &step, disposal); err != nil {
				return "", err
			}
			if err := o.persistStepNotifications(ctx, &step, rule, alert, "work_order_failure", reason); err != nil {
				return "", err
			}
			step.Status, step.ErrorMsg, step.NextPollAt, step.UpdatedAt, step.PendingOutcome = StepStatusFailed, reason, nil, now, nil
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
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
			if step.HealCompletionAt == nil {
				completionAt := now.Truncate(time.Millisecond)
				step.HealCompletionAt = &completionAt
				step.UpdatedAt = now
				if err := o.store.UpdateStepExecution(ctx, step); err != nil {
					return "", err
				}
			}
			nextStatus := DisposalStatusManual
			summary := "auto heal finished; switched to manual"
			if step.CloseOnFinish {
				if !projected {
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
						EffectiveAt:  *step.HealCompletionAt,
					}); err != nil {
						return "", fmt.Errorf("close alert on heal finish: %w", err)
					}
					_ = o.store.CancelRemindersByAlert(ctx, step.BKTenantID, step.AlertID, nil, now)
					_ = o.store.CancelUpgradesByAlert(ctx, step.BKTenantID, step.AlertID, now)
				}
				nextStatus = DisposalStatusHealClosed
				summary = "auto heal finished and alert closed"
			}
			disposal := AlertDisposal{
				Status:      nextStatus,
				OperationID: webOperationID,
				Action:      ActionAutoHeal,
				PolicyID:    policyID,
				HealTaskID:  step.ExternalID,
				HealTaskURL: step.ExternalURL,
				Assignees:   currentAssignees(alert),
				UpdatedAt:   now,
				Summary:     summary,
			}
			if err := o.projectSettledStep(ctx, &step, disposal); err != nil {
				return "", err
			}
			if err := o.persistStepNotifications(ctx, &step, rule, alert, "self_heal_finish", summary); err != nil {
				return "", err
			}
			step.Status, step.ErrorMsg, step.NextPollAt, step.UpdatedAt, step.PendingOutcome = StepStatusSucceeded, "", nil, now, nil
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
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
				disposal := AlertDisposal{
					Status:      DisposalStatusHealing,
					OperationID: webOperationID,
					Action:      ActionAutoHeal,
					PolicyID:    policyID,
					UpdatedAt:   now,
					Assignees:   currentAssignees(alert),
					Summary:     fmt.Sprintf("auto heal retry %d/%d scheduled: %s", step.RetryCount, step.MaxRetries, reason),
				}
				if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
					return "", err
				}
				step.PendingOutcome = nil
				step.ExternalURL = ""
				return DisposalStatusHealing, o.store.UpdateStepExecution(ctx, step)
			}

			disposal := AlertDisposal{
				Status:      DisposalStatusHealFailed,
				OperationID: webOperationID,
				Action:      ActionAutoHeal,
				PolicyID:    policyID,
				HealTaskID:  step.ExternalID,
				HealTaskURL: step.ExternalURL,
				Assignees:   currentAssignees(alert),
				UpdatedAt:   now,
				Summary:     reason,
			}
			if err := o.projectSettledStep(ctx, &step, disposal); err != nil {
				return "", err
			}
			if err := o.persistStepNotifications(ctx, &step, rule, alert, "self_heal_failure", reason); err != nil {
				return "", err
			}
			step.Status, step.ErrorMsg, step.NextPollAt, step.UpdatedAt, step.PendingOutcome = StepStatusFailed, reason, nil, now, nil
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return "", err
			}
			_ = o.store.UpdateDecisionStatus(ctx, step.BKTenantID, step.ActionID, DecisionStatusFailed, now)
			return DisposalStatusHealFailed, nil
		}
	}

	return currentDisposalStatus(alert), nil
}

func (o *Orchestrator) settleApprovalStepLocked(ctx context.Context, req DispositionOperationRequest, recordID, status, reason string, now time.Time) (bool, error) {
	steps, err := o.store.ListStepsByAlert(ctx, req.BKTenantID, req.AlertID)
	if err != nil {
		return false, err
	}
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.ApprovalRecordID == "" || step.ApprovalRecordID != recordID {
			continue
		}
		if step.Status == StepStatusWaitingApproval {
			step.Status, step.ErrorMsg, step.NextPollAt, step.UpdatedAt = status, reason, nil, now
			step.ApprovalOperationID = req.OperationID
			step.ApprovalOperator = req.Operator
			if err := o.store.UpdateStepExecution(ctx, step); err != nil {
				return false, err
			}
		} else if step.Status != status || step.ApprovalOperationID != req.OperationID || step.ApprovalOperator != req.Operator {
			return false, ErrOperationConflict
		}
		decisionStatus := DecisionStatusCompleted
		if status == StepStatusCancelled {
			decisionStatus = DecisionStatusCancelled
		}
		return true, o.store.UpdateDecisionStatus(ctx, req.BKTenantID, step.ActionID, decisionStatus, now)
	}
	return false, ErrOperationConflict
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

// failedHealForm returns the frozen workflow form for the latest fully failed self-heal.
func (o *Orchestrator) failedHealForm(ctx context.Context, tenantID, alertID string) (map[string]any, error) {
	owner, err := o.ownership.Owner(ctx, tenantID, alertID)
	if err != nil {
		return nil, err
	}
	if owner != OwnerLinkd {
		return nil, ErrNotFound
	}
	steps, err := o.store.ListStepsByAlert(ctx, tenantID, alertID)
	if err != nil {
		return nil, err
	}
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.ActionType != string(ActionAutoHeal) {
			continue
		}
		if step.Status != StepStatusFailed {
			return nil, ErrNotFound
		}
		rule, err := o.loadFrozenRuleLocked(ctx, tenantID, step.ActionID)
		if err != nil {
			return nil, err
		}
		params := make(map[string]any, len(rule.Params))
		for key, value := range rule.Params {
			if key == "_operator" || key == "_creator" {
				continue
			}
			if rule.Plugin.Name == "kac_manual" {
				var decoded any
				if err := json.Unmarshal([]byte(value), &decoded); err != nil {
					return nil, err
				}
				params[key] = decoded
			} else {
				params[key] = value
			}
		}
		return map[string]any{"bk_tenant_id": tenantID, "alert_id": alertID,
			"auto_execute_id": rule.HealFlowID, "auto_execute_retry_time": step.MaxRetries, "params": params}, nil
	}
	return nil, ErrNotFound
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

// projectSettledStep runs under the alert lease. A subsequent manual action may
// update the alert once this checkpoint exists, while delivery remains retryable.
func (o *Orchestrator) projectSettledStep(ctx context.Context, step *storage.StepExecutionRecord, disposal AlertDisposal) error {
	var outcome stepOutcome
	if err := json.Unmarshal([]byte(*step.PendingOutcome), &outcome); err != nil {
		return err
	}
	if outcome.Projected {
		return nil
	}
	if err := o.updater.UpdateAlertDisposal(ctx, step.BKTenantID, step.AlertID, disposal); err != nil {
		return err
	}
	outcome.Projected = true
	wire, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	payload := string(wire)
	step.PendingOutcome = &payload
	return o.store.UpdateStepExecution(ctx, *step)
}

func (o *Orchestrator) persistStepNotifications(ctx context.Context, step *storage.StepExecutionRecord, rule *MatchedHandleRule, alert AlertView, scene, remark string) error {
	if rule == nil {
		return nil
	}
	var outcome stepOutcome
	if err := json.Unmarshal([]byte(*step.PendingOutcome), &outcome); err != nil {
		return err
	}
	if outcome.Notifications == nil {
		messages, err := o.workflowNotifications(ctx, *step, *rule, alert, scene, remark)
		if err != nil {
			return err
		}
		outcome.Notifications = &messages
		encoded, err := json.Marshal(outcome)
		if err != nil {
			return err
		}
		payload := string(encoded)
		step.PendingOutcome = &payload
		if err := o.store.UpdateStepExecution(ctx, *step); err != nil {
			return err
		}
	}
	return o.enqueueNotifications(ctx, *outcome.Notifications)
}

func (o *Orchestrator) workflowNotifications(ctx context.Context, step storage.StepExecutionRecord, rule MatchedHandleRule, alert AlertView, scene, remark string) ([]NotifyMessage, error) {
	if rule.WebOperationID != "" {
		var messages []NotifyMessage
		for _, recipient := range rule.WebNotifyRecipients {
			messages = append(messages, notificationMessages(step.BKTenantID, step.AlertID, rule.WebOperationID, scene, 1,
				NotifyPlan{Methods: []string{recipient.Channel}}, []string{recipient.Username}, alert, remark)...)
		}
		return messages, nil
	}
	if len(rule.Notify.Scenes) > 0 && !containsString(rule.Notify.Scenes, scene) {
		return nil, nil
	}
	recipients, err := o.assignees.ResolveAssignees(ctx, step.BKTenantID, step.AlertID, rule.Assignees, o.now())
	if err != nil {
		return nil, err
	}
	if len(recipients) == 0 && alert.Disposal != nil {
		recipients = alert.Disposal.Assignees
	}
	if len(recipients) == 0 && len(rule.Notify.Methods) > 0 {
		recipients = []string{"system"}
	}
	return notificationMessages(step.BKTenantID, step.AlertID, step.ActionID, scene, 1, rule.Notify, recipients, alert, remark), nil
}

func (o *Orchestrator) enqueueAndMaybeSend(ctx context.Context, tenantID, alertID, actionID, scene string, round int, plan NotifyPlan, recipients []string, alert AlertView, remark string) {
	if err := o.enqueueNotifications(ctx, notificationMessages(tenantID, alertID, actionID, scene, round, plan, recipients, alert, remark)); err != nil {
		o.logger.WarnContext(ctx, "enqueue handle notification failed", "bk_tenant_id", tenantID, "alert_id", alertID, "error", err)
	}
}

func notificationMessages(
	tenantID, alertID, actionID, scene string,
	round int,
	plan NotifyPlan,
	recipients []string,
	alert AlertView,
	remark string,
) []NotifyMessage {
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

	return messages
}

func (o *Orchestrator) enqueueNotifications(ctx context.Context, messages []NotifyMessage) error {
	now := o.now()
	var enqueueErr error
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
			enqueueErr = errors.Join(enqueueErr, fmt.Errorf("enqueue notification %s: %w", msg.DeliveryKey, err))
			continue
		}
		if !created || o.disableImmediateNotify || o.notifier == nil {
			continue
		}
		o.deliverNotificationRecord(ctx, rec, msg, now)
	}
	return enqueueErr
}

func (o *Orchestrator) deliverNotificationRecord(ctx context.Context, rec storage.NotificationRecord, msg NotifyMessage, now time.Time) {
	if err := o.updateNotificationDelivery(ctx, &rec, msg, now); err != nil {
		o.logger.WarnContext(ctx, "save notification delivery failed", "error", err, "delivery_key", msg.DeliveryKey)
	}
}

func (o *Orchestrator) updateNotificationDelivery(ctx context.Context, rec *storage.NotificationRecord, msg NotifyMessage, now time.Time) error {
	if err := o.notifier.Send(ctx, msg); err != nil {
		rec.RetryCount++
		rec.LastError = err.Error()
		if rec.RetryCount >= rec.MaxRetries {
			rec.Status = NotificationStatusExhausted
		} else {
			rec.Status = NotificationStatusFailed
		}
	} else {
		rec.Status = NotificationStatusSent
		rec.LastError = ""
		rec.SentAt = &now
	}
	rec.UpdatedAt = now
	rec.NextRetryAt = nil
	if rec.Status == NotificationStatusFailed || msg.Metadata["log_id"] != "" {
		nextRetry := now.Add(time.Duration(max(rec.RetryCount, 1)*15) * time.Second)
		rec.NextRetryAt = &nextRetry
	}
	return o.store.UpdateNotification(ctx, *rec)
}

func (o *Orchestrator) publishNotificationRollup(ctx context.Context, msg NotifyMessage, now time.Time) error {
	lease, err := o.leases.Acquire(ctx, msg.BKTenantID, msg.AlertID, o.leaseTTL)
	if err != nil {
		return err
	}
	defer func() { _ = o.leases.Release(context.WithoutCancel(ctx), lease) }()
	alert, err := o.alerts.GetAlertView(ctx, msg.BKTenantID, msg.AlertID)
	if err != nil {
		return err
	}
	disposal := AlertDisposal{Status: DisposalStatusUnassigned, UpdatedAt: now}
	if alert.Disposal != nil {
		disposal = *alert.Disposal
	}
	if msg.Scene == string(ManualActionShieldNotify) {
		if alert.LastShieldOperationID != msg.ActionID || alert.IsLifecycleTerminal() {
			return nil
		}
	} else if disposal.OperationID != msg.ActionID {
		return nil
	}
	records, err := o.store.ListNotificationsByAlert(ctx, msg.BKTenantID, msg.AlertID)
	if err != nil {
		return err
	}
	var sent, failed, pending int
	for _, record := range records {
		if record.ActionID != msg.ActionID || record.Scene != msg.Scene {
			continue
		}
		switch record.Status {
		case NotificationStatusSent:
			sent++
		case NotificationStatusFailed, NotificationStatusExhausted:
			failed++
		default:
			pending++
		}
	}
	var status string
	switch {
	case sent > 0 && failed > 0:
		status = "partial_failure"
	case failed > 0:
		status = "failure"
	case sent > 0 && pending == 0:
		status = "success"
	}
	if status == "" || status == disposal.NotifyStatus {
		return nil
	}
	disposal.NotifyStatus = status
	return o.updater.UpdateAlertDisposal(ctx, msg.BKTenantID, msg.AlertID, disposal)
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
	extra, _ := json.Marshal([]any{req.NeedNotify, req.NotifyRecipients, req.TicketSystemID, req.TicketFlowID, req.HealFlowID, req.ExecParams, req.RetryTimes, req.CloseAfterHealing})
	if req.NeedNotify != nil || req.Action == ManualActionManualTicket || req.Action == ManualActionManualHeal {
		raw += "\x00" + string(extra)
	}
	if req.RequireCurrentAssignee || req.RequireUnassigned {
		raw += fmt.Sprintf("\x00authorization:%t:%t", req.RequireCurrentAssignee, req.RequireUnassigned)
	}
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
