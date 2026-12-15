// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package handle 实现 Linkd 2.0 独立告警处理进程（linkd run handle）的完整处置编排内核、
// 五级仲裁与决策冻结、四大处置动作状态机、外部原子动作对接、Redis Stream 消费者、
// 内部 HTTP API 及五类异步后台 Worker。
//
// 本包通过消费方窄接口与告警仓储、策略求值、生命周期关闭、外部动作执行器及通知渠道解耦，
// 保证只驱动 Alert.disposal 状态流转，不修改告警核心事实且不绕过 Lifecycle 写入真实终态。
package handle

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// DisposalStatus 表示告警在 Handle 维度的处置状态。
type DisposalStatus string

const (
	DisposalStatusUnassigned   DisposalStatus = "unassigned"
	DisposalStatusWaiting      DisposalStatus = "waiting"
	DisposalStatusManual       DisposalStatus = "manual"
	DisposalStatusTicket       DisposalStatus = "ticket"
	DisposalStatusApproval     DisposalStatus = "approval"
	DisposalStatusHealing      DisposalStatus = "healing"
	DisposalStatusHealFailed   DisposalStatus = "heal_failed"
	DisposalStatusAutoClosed   DisposalStatus = "auto_closed"
	DisposalStatusManualClosed DisposalStatus = "manual_closed"
	DisposalStatusTicketClosed DisposalStatus = "ticket_closed"
	DisposalStatusHealClosed   DisposalStatus = "heal_closed"
)

// IsTerminal 报告当前处置状态是否已进入关闭终态。
func (s DisposalStatus) IsTerminal() bool {
	switch s {
	case DisposalStatusAutoClosed, DisposalStatusManualClosed, DisposalStatusTicketClosed, DisposalStatusHealClosed:
		return true
	default:
		return false
	}
}

// ActionType 表示 AlertHandlePolicy 的四大主处置动作。
type ActionType string

const (
	ActionAutoClose    ActionType = "auto_close"
	ActionAutoHeal     ActionType = "auto_heal"
	ActionCreateTicket ActionType = "create_ticket"
	ActionDispatch     ActionType = "dispatch"
)

// TriggerCause 描述上游 Lifecycle 产生处置触发的原因。
type TriggerCause string

const (
	TriggerCauseActivated         TriggerCause = "activated"
	TriggerCauseOwnerRegistration TriggerCause = "register_owner"
	TriggerCauseUnshielded        TriggerCause = "unshielded"
	TriggerCauseUnconverged       TriggerCause = "unconverged"
	TriggerCauseSeverityUpgraded  TriggerCause = "severity_upgraded"
	TriggerCauseRecovered         TriggerCause = "recovered"
	TriggerCauseClosed            TriggerCause = "closed"
)

// DecisionStatus 表示 handle_execute_decisions 记录的编排生命周期状态。
const (
	DecisionStatusFrozen          = "frozen"
	DecisionStatusWaitingApproval = "waiting_approval"
	DecisionStatusRunning         = "running"
	DecisionStatusCompleted       = "completed"
	DecisionStatusFailed          = "failed"
	DecisionStatusCancelled       = "cancelled"
)

// StepStatus 表示 handle_step_executions 记录的外部步骤阶段状态。
const (
	StepStatusPending         = "pending"
	StepStatusWaitingApproval = "waiting_approval"
	StepStatusApproved        = "approved"
	StepStatusCreating        = "creating"
	StepStatusStarting        = "starting"
	StepStatusRunning         = "running"
	StepStatusUnknown         = "unknown"
	StepStatusSucceeded       = "succeeded"
	StepStatusFailed          = "failed"
	StepStatusRejected        = "rejected"
	StepStatusCancelled       = "cancelled"
)

// ReminderKind 表示 handle_reminders 的提醒类型。
const (
	ReminderKindDelayInitial = "delay_initial"
	ReminderKindNotResponse  = "not_response"
	ReminderKindNotClose     = "not_close"
)

// NotificationStatus 表示 handle_notifications 的送达状态。
const (
	NotificationStatusPending   = "pending"
	NotificationStatusSent      = "sent"
	NotificationStatusFailed    = "failed"
	NotificationStatusExhausted = "exhausted"
)

// ManualAction 表示 POST /internal/handle/disposition-operation 支持的人工处置命令。
type ManualAction string

const (
	ManualActionClaim          ManualAction = "claim"
	ManualActionRespond        ManualAction = "respond"
	ManualActionManualDispatch ManualAction = "manual_dispatch"
	ManualActionApprove        ManualAction = "approve"
	ManualActionReject         ManualAction = "reject"
	ManualActionManualClose    ManualAction = "manual_close"
	ManualActionShieldNotify   ManualAction = "quick_shield"
	ManualActionOnlyResponse   ManualAction = "only_response"
	ManualActionManualTicket   ManualAction = "manual_ticket"
	ManualActionManualHeal     ManualAction = "manual_heal"
)

// ActionCapability 表示发往外部原子动作执行器的能力名称。
type ActionCapability string

const (
	CapabilityNotifyDisposition ActionCapability = "notify_disposition"
	CapabilityResolveAssignees  ActionCapability = "resolve_assignees"
	CapabilityCreateTicket      ActionCapability = "create_ticket"
	CapabilityQueryTicket       ActionCapability = "query_ticket"
	CapabilityLookupTicket      ActionCapability = "lookup_ticket"
	CapabilityTicketClosePolicy ActionCapability = "ticket_close_policy"
	CapabilityStartHeal         ActionCapability = "start_heal"
	CapabilityQueryHeal         ActionCapability = "query_heal"
	CapabilityAnalyze           ActionCapability = "analyze"
)

// ActionOutcome 表示外部原子动作执行器的四态标准化返回。
type ActionOutcome string

const (
	OutcomeSucceeded ActionOutcome = "succeeded"
	OutcomeAccepted  ActionOutcome = "accepted"
	OutcomeRejected  ActionOutcome = "rejected"
	OutcomeUnknown   ActionOutcome = "unknown"
)

// 业务与并发哨兵错误。
var (
	ErrInvalidInput           = errors.New("handle: invalid input")
	ErrNotFound               = errors.New("handle: not found")
	ErrLeaseBusy              = errors.New("handle: alert lease is busy")
	ErrLeaseLost              = errors.New("handle: alert lease is lost")
	ErrOperationConflict      = errors.New("handle: operation id conflict with different parameters")
	ErrInvalidStateTransition = errors.New("handle: invalid disposal state transition")
	ErrAlertAlreadyClosed     = errors.New("handle: alert is already closed")
	ErrForbidden              = errors.New("handle: operator not permitted")
	ErrResponseTooLarge       = errors.New("handle: action executor response exceeds byte budget")
)

// TriggerRequest 是 Lifecycle 发往 Handle 的处置触发信封。
type TriggerRequest struct {
	BKTenantID       string       `json:"bk_tenant_id"`
	AlertID          string       `json:"linkd_alert_id"`
	ActionID         string       `json:"action_id"`
	TriggerCause     TriggerCause `json:"trigger_cause"`
	EvaluatedAt      time.Time    `json:"evaluated_at"`
	AlertVersion     int64        `json:"alert_version,omitempty"`
	AlertSnapshotRef string       `json:"alert_snapshot_ref,omitempty"`
	NewNativeAlert   bool         `json:"new_native_alert,omitempty"`
}

// UnmarshalJSON 同时兼容 linkd_alert_id 与 alert_id 字段名，方便上游集成。
func (r *TriggerRequest) UnmarshalJSON(data []byte) error {
	type alias TriggerRequest
	var aux struct {
		alias
		AltAlertID string `json:"alert_id"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = TriggerRequest(aux.alias)
	if strings.TrimSpace(r.AlertID) == "" && strings.TrimSpace(aux.AltAlertID) != "" {
		r.AlertID = aux.AltAlertID
	}
	return nil
}

// AlertDisposal 表示写回 Alert.disposal 的结构化处置快照。
type AlertDisposal struct {
	Status           DisposalStatus `json:"status"`
	Action           ActionType     `json:"action,omitempty"`
	PolicyID         string         `json:"policy_id,omitempty"`
	Assignees        []string       `json:"assignees,omitempty"`
	Responder        string         `json:"responder,omitempty"`
	TicketID         string         `json:"ticket_id,omitempty"`
	TicketURL        string         `json:"ticket_url,omitempty"`
	HealTaskID       string         `json:"heal_task_id,omitempty"`
	HealTaskURL      string         `json:"heal_task_url,omitempty"`
	OperationID      string         `json:"operation_id,omitempty"`
	ApprovalRecordID string         `json:"approval_record_id,omitempty"`
	NotifyStatus     string         `json:"notify_status,omitempty"`
	UpdatedAt        time.Time      `json:"updated_at"`
	Summary          string         `json:"summary,omitempty"`
}

// AlertView 是 Handle 消费的只读告警视图，避免直接耦合底层完整仓储实现。
type AlertView struct {
	BKTenantID            string         `json:"bk_tenant_id"`
	AlertID               string         `json:"alert_id"`
	Space                 string         `json:"space,omitempty"`
	BKBizID               int64          `json:"bk_biz_id,omitempty"`
	Status                string         `json:"status"` // active | recovered | closed
	EndOperationID        string         `json:"end_operation_id,omitempty"`
	LastShieldOperationID string         `json:"last_shield_operation_id,omitempty"`
	ResponseState         string         `json:"response_state,omitempty"`
	Severity              string         `json:"severity"`
	Title                 string         `json:"title"`
	Content               string         `json:"content"`
	Object                string         `json:"object"`
	ModelID               string         `json:"model_id,omitempty"`
	ModelInstID           string         `json:"model_inst_id,omitempty"`
	SourceName            string         `json:"source_name,omitempty"`
	EventSourceID         string         `json:"event_source_id,omitempty"`
	Dimensions            map[string]any `json:"dimensions,omitempty"`
	Labels                map[string]any `json:"labels,omitempty"`
	ExtraData             map[string]any `json:"extra_data,omitempty"`
	Disposal              *AlertDisposal `json:"disposal,omitempty"`
	UpdatedAt             time.Time      `json:"updated_at"`
}

// IsLifecycleTerminal 报告告警在 Lifecycle 维度是否已恢复或已关闭。
func (a AlertView) IsLifecycleTerminal() bool {
	return a.Status == "recovered" || a.Status == "closed"
}

// LookupField 按标准字段名或点分路径解析只读告警字段，供纯大括号模板 {{field}} 使用。
func (a AlertView) LookupField(field string) (any, bool) {
	field = strings.TrimSpace(field)
	switch field {
	case "alert_id":
		return a.AlertID, a.AlertID != ""
	case "bk_tenant_id":
		return a.BKTenantID, a.BKTenantID != ""
	case "bk_biz_id":
		return a.BKBizID, true
	case "space":
		return a.Space, a.Space != ""
	case "severity", "level":
		return a.Severity, a.Severity != ""
	case "title", "name":
		return a.Title, a.Title != ""
	case "content":
		return a.Content, a.Content != ""
	case "object":
		return a.Object, a.Object != ""
	case "model_id":
		return a.ModelID, a.ModelID != ""
	case "model_inst_id":
		return a.ModelInstID, a.ModelInstID != ""
	case "source_name":
		return a.SourceName, a.SourceName != ""
	case "event_source_id":
		return a.EventSourceID, a.EventSourceID != ""
	}
	if rest, ok := strings.CutPrefix(field, "dimensions."); ok {
		return lookupNested(a.Dimensions, rest)
	}
	if rest, ok := strings.CutPrefix(field, "labels."); ok {
		return lookupNested(a.Labels, rest)
	}
	if rest, ok := strings.CutPrefix(field, "extra_data."); ok {
		return lookupNested(a.ExtraData, rest)
	}
	if v, ok := lookupNested(a.ExtraData, field); ok {
		return v, true
	}
	return nil, false
}

func lookupNested(m map[string]any, path string) (any, bool) {
	if len(m) == 0 || path == "" {
		return nil, false
	}
	if v, ok := m[path]; ok {
		return v, true
	}
	parts := strings.Split(path, ".")
	var cur any = m
	for _, part := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[part]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// AssigneeSelector 表示分派对象、审批人或升级目标的声明式选择器。
type AssigneeSelector struct {
	DutyGroups  []string `json:"dutyGroups,omitempty"`
	Users       []string `json:"users,omitempty"`
	Groups      []string `json:"groups,omitempty"`
	Departments []string `json:"departments,omitempty"`
}

// IsEmpty 报告四类选人来源是否全部为空。
func (s AssigneeSelector) IsEmpty() bool {
	return len(s.DutyGroups) == 0 && len(s.Users) == 0 && len(s.Groups) == 0 && len(s.Departments) == 0
}

// RobotConfig 描述群机器人外发配置。
type RobotConfig struct {
	Channel string `json:"channel"`
	RobotID string `json:"robotId"`
	AtType  string `json:"atType,omitempty"`
}

// UpgradePolicy 描述分派超时未响应后的升级计划。
type UpgradePolicy struct {
	AfterMinutes int              `json:"afterMinutes"`
	Assignees    AssigneeSelector `json:"assignees"`
}

// NotifyPlan 描述处置动作关联的通知场景、延迟、周期提醒与升级策略。
type NotifyPlan struct {
	Scenes                   []string       `json:"scenes,omitempty"`
	DelaySeconds             int            `json:"delaySeconds,omitempty"`
	Methods                  []string       `json:"methods,omitempty"`
	Robots                   []RobotConfig  `json:"robots,omitempty"`
	NotResponseRemindMinutes int            `json:"notResponseRemindMinutes,omitempty"`
	NotCloseRemindMinutes    int            `json:"notCloseRemindMinutes,omitempty"`
	Upgrade                  *UpgradePolicy `json:"upgrade,omitempty"`
}

// PluginRef 冻结本轮处理步骤所绑定的外部插件名称与版本号，避免在途漂移。
type PluginRef struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

// MatchedHandleRule 表示策略求值命中并参与五级仲裁的一条 AlertHandlePolicy 规则。
type MatchedHandleRule struct {
	WebOperationID        string            `json:"web_operation_id,omitempty"`
	WebNotifyRecipients   []NotifyRecipient `json:"web_notify_recipients,omitempty"`
	PolicyID              string            `json:"policy_id"`
	PolicyVersion         int64             `json:"policy_version"`
	PolicyUpdatedAt       time.Time         `json:"policy_updated_at"`
	RuleID                string            `json:"rule_id"`
	BindingsDigest        string            `json:"bindings_digest,omitempty"`
	Priority              int               `json:"priority"`
	Action                ActionType        `json:"action"`
	Plugin                PluginRef         `json:"plugin,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Assignees             AssigneeSelector  `json:"assignees,omitempty"`
	Remark                string            `json:"remark,omitempty"`
	TicketSystemID        string            `json:"ticket_system_id,omitempty"`
	TicketFlowID          string            `json:"ticket_flow_id,omitempty"`
	HealFlowID            string            `json:"heal_flow_id,omitempty"`
	NeedApproval          bool              `json:"need_approval,omitempty"`
	Approvers             AssigneeSelector  `json:"approvers,omitempty"`
	RetryTimes            int               `json:"retry_times,omitempty"`
	CloseAlertOnFinish    bool              `json:"close_alert_on_finish,omitempty"`
	ReadTicketClosePolicy bool              `json:"read_ticket_close_policy,omitempty"`
	Params                map[string]string `json:"params,omitempty"`
	Notify                NotifyPlan        `json:"notify,omitempty"`
}

// FrozenPlan 序列化保存在 handle_execute_decisions.frozen_plan_json 中，
// 确保运行中修改或停用策略不影响已在途处置实例。
type FrozenPlan struct {
	Matched      bool               `json:"matched"`
	TriggerCause TriggerCause       `json:"trigger_cause"`
	EvaluatedAt  time.Time          `json:"evaluated_at"`
	Rule         *MatchedHandleRule `json:"rule,omitempty"`
}

// CloseAlertCommand 是发往 Lifecycle 的单向关闭告警指令。
type CloseAlertCommand struct {
	BKTenantID   string    `json:"bk_tenant_id"`
	AlertID      string    `json:"alert_id"`
	OperationID  string    `json:"operation_id"`
	OperatorKind string    `json:"operator_kind"` // system | user
	Operator     string    `json:"operator,omitempty"`
	Reason       string    `json:"reason"`
	CloseSource  string    `json:"close_source"` // auto_close | manual_close | ticket_close | heal_close
	EffectiveAt  time.Time `json:"effective_at"`
}

// ActionExecuteRequest 是 Handle 发往外部原子动作执行器的统一请求契约。
type ActionExecuteRequest struct {
	BKTenantID     string            `json:"bk_tenant_id"`
	AlertID        string            `json:"alert_id"`
	ActionID       string            `json:"action_id"`
	StepID         string            `json:"step_id"`
	OperationID    string            `json:"operation_id"`
	Provider       string            `json:"provider,omitempty"`
	PluginName     string            `json:"plugin_name,omitempty"`
	PluginVersion  string            `json:"plugin_version,omitempty"`
	Operator       string            `json:"operator,omitempty"`
	Capability     ActionCapability  `json:"capability"`
	TicketSystemID string            `json:"ticket_system_id,omitempty"`
	TicketFlowID   string            `json:"ticket_flow_id,omitempty"`
	HealFlowID     string            `json:"heal_flow_id,omitempty"`
	ExternalID     string            `json:"external_id,omitempty"`
	QueryOnly      bool              `json:"query_only,omitempty"`
	Params         map[string]string `json:"params,omitempty"`
	AlertContext   map[string]any    `json:"alert_context,omitempty"`
	TimeoutMS      int64             `json:"timeout_ms,omitempty"`
}

// ExternalTaskRef 描述外部工单或自愈平台返回的任务引用与归一化状态。
type ExternalTaskRef struct {
	Provider    string `json:"provider,omitempty"`
	ExternalID  string `json:"external_id,omitempty"`
	ExternalURL string `json:"external_url,omitempty"`
	Status      string `json:"status,omitempty"` // running | succeeded | failed | rejected | cancelled | unknown
	RawVersion  string `json:"raw_version,omitempty"`
}

// ActionExecuteResponse 是外部原子动作执行器的统一响应契约。
type ActionExecuteResponse struct {
	Outcome        ActionOutcome    `json:"outcome"`
	ExternalRef    *ExternalTaskRef `json:"external_ref,omitempty"`
	AnalysisResult map[string]any   `json:"analysis_result,omitempty"`
	ErrorCode      string           `json:"error_code,omitempty"`
	Reason         string           `json:"reason,omitempty"`
}

// NotifyMessage 是传给 Notifier 的单条细粒度送达消息。
type NotifyMessage struct {
	BKTenantID  string            `json:"bk_tenant_id"`
	AlertID     string            `json:"alert_id"`
	ActionID    string            `json:"action_id,omitempty"`
	DeliveryKey string            `json:"delivery_key"`
	Scene       string            `json:"scene"`
	Round       int               `json:"round"`
	Channel     string            `json:"channel"`
	Recipient   string            `json:"recipient"`
	Title       string            `json:"title,omitempty"`
	Content     string            `json:"content,omitempty"`
	Remark      string            `json:"remark,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// TriggerResult 总结一次处置触发的处理结论。
type TriggerResult struct {
	BKTenantID     string         `json:"bk_tenant_id"`
	AlertID        string         `json:"alert_id"`
	ActionID       string         `json:"action_id"`
	OwnedByOther   bool           `json:"owned_by_other,omitempty"`
	ReusedFrozen   bool           `json:"reused_frozen,omitempty"`
	Matched        bool           `json:"matched"`
	PolicyID       string         `json:"policy_id,omitempty"`
	RuleID         string         `json:"rule_id,omitempty"`
	Action         ActionType     `json:"action,omitempty"`
	DisposalStatus DisposalStatus `json:"disposal_status,omitempty"`
}

// DispositionOperationRequest 描述人工处置接口的入参契约。
type DispositionOperationRequest struct {
	BKTenantID             string            `json:"bk_tenant_id"`
	AlertID                string            `json:"alert_id"`
	OperationID            string            `json:"operation_id"`
	Action                 ManualAction      `json:"action"`
	Operator               string            `json:"operator"`
	Assignees              []string          `json:"assignees,omitempty"`
	ApprovalRecordID       string            `json:"approval_record_id,omitempty"`
	Reason                 string            `json:"reason,omitempty"`
	OccurredAt             time.Time         `json:"occurred_at,omitempty"`
	ConfirmedOnly          bool              `json:"confirmed_only,omitempty"`
	RequireCurrentAssignee bool              `json:"require_current_assignee,omitempty"`
	RequireUnassigned      bool              `json:"require_unassigned,omitempty"`
	NeedNotify             *bool             `json:"need_notify,omitempty"`
	NotifyRecipients       []NotifyRecipient `json:"notify_recipients,omitempty"`
	TicketSystemID         string            `json:"ticket_system_id,omitempty"`
	TicketFlowID           string            `json:"ticket_flow_id,omitempty"`
	HealFlowID             string            `json:"heal_flow_id,omitempty"`
	ExecParams             map[string]any    `json:"exec_params,omitempty"`
	RetryTimes             int               `json:"retry_times,omitempty"`
	CloseAfterHealing      bool              `json:"close_after_healing,omitempty"`
}

// NotifyRecipient freezes a selected channel for a single user.
type NotifyRecipient struct {
	Username string `json:"username"`
	Channel  string `json:"channel"`
}

// DispositionOperationResponse 描述人工处置接口的执行结果。
type DispositionOperationResponse struct {
	OK             bool           `json:"ok"`
	Idempotent     bool           `json:"idempotent,omitempty"`
	Confirmed      bool           `json:"confirmed,omitempty"`
	AlertID        string         `json:"alert_id"`
	OperationID    string         `json:"operation_id"`
	DisposalStatus DisposalStatus `json:"disposal_status,omitempty"`
	Assignees      []string       `json:"assignees,omitempty"`
	HealTaskID     string         `json:"heal_task_id,omitempty"`
}

// CallbackEvent 描述外部工单或自愈平台发回的归一化异步回调。
type CallbackEvent struct {
	BKTenantID  string         `json:"bk_tenant_id"`
	Provider    string         `json:"provider"`
	ExternalID  string         `json:"external_id"`
	OperationID string         `json:"operation_id,omitempty"`
	EventID     string         `json:"event_id"`
	Status      string         `json:"status"` // running | succeeded | finished | closed | failed | rejected | cancelled
	Result      map[string]any `json:"result,omitempty"`
	ErrorMsg    string         `json:"error_msg,omitempty"`
	OccurredAt  time.Time      `json:"occurred_at,omitempty"`
}

// CallbackResponse 描述外部回调接口的处理结果。
type CallbackResponse struct {
	OK             bool           `json:"ok"`
	Duplicate      bool           `json:"duplicate,omitempty"`
	Pending        bool           `json:"pending,omitempty"`
	Ignored        bool           `json:"ignored,omitempty"`
	StepID         string         `json:"step_id,omitempty"`
	DisposalStatus DisposalStatus `json:"disposal_status,omitempty"`
}
