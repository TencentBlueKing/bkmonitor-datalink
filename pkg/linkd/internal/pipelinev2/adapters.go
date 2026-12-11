// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package pipelinev2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/policyv2"
	"linkd/internal/store"
)

var (
	_ handle.PolicyEvaluator      = (*HandlePolicyEvaluator)(nil)
	_ handle.AlertViewReader      = (*AlertStoreAdapter)(nil)
	_ handle.AlertDisposalUpdater = (*AlertStoreAdapter)(nil)
)

// HandlePolicyEvaluator 实现 handle.PolicyEvaluator，将 policyv2 的 AlertHandlePolicy
// 直接桥接给 handle.Orchestrator 执行五级仲裁与处置编排。
type HandlePolicyEvaluator struct {
	catalog   PolicyCatalog
	targets   policyv2.TargetResolver
	calendars policyv2.CalendarProvider
	cache     *compiledPolicyCache
}

// NewHandlePolicyEvaluator 构造 AlertHandlePolicy 桥接求值器。
func NewHandlePolicyEvaluator(
	catalog PolicyCatalog,
	targetResolver policyv2.TargetResolver,
	calendar policyv2.CalendarProvider,
) *HandlePolicyEvaluator {
	return &HandlePolicyEvaluator{
		catalog:   catalog,
		targets:   targetResolver,
		calendars: calendar,
		cache:     newCompiledPolicyCache(),
	}
}

// Evaluate 加载当前租户所有启用的 AlertHandlePolicy，基于 TriggerRequest.EvaluatedAt 与 AlertView
// 逐条求值，返回所有命中的规则切片供 handle.Arbitrate 执行五级确定性仲裁。
func (e *HandlePolicyEvaluator) Evaluate(
	ctx context.Context,
	req handle.TriggerRequest,
	alert handle.AlertView,
) ([]handle.MatchedHandleRule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e == nil || e.catalog == nil {
		return nil, fmt.Errorf("%w: handle policy evaluator catalog is nil", ErrInvalidInput)
	}
	snap, err := e.catalog.ListActiveReleases(ctx, req.BKTenantID, policyv2.KindHandle)
	if err != nil {
		return nil, fmt.Errorf("load handle policies: %w", err)
	}

	evalAt := req.EvaluatedAt
	if evalAt.IsZero() {
		evalAt = time.Now().UTC()
	} else {
		evalAt = evalAt.UTC()
	}

	space := strings.TrimSpace(alert.Space)
	if space == "" {
		space = strconv.FormatInt(alert.BKBizID, 10)
	}
	targetInput := policyv2.TargetMatchInput{
		TenantID:   req.BKTenantID,
		Space:      space,
		ModelID:    alert.ModelID,
		InstanceID: alert.ModelInstID,
	}

	matched := make([]handle.MatchedHandleRule, 0)
	for _, rel := range snap.Releases {
		if rel.Deleted || rel.Spec == nil || !rel.Spec.Policy.Metadata.IsEnabled() {
			continue
		}
		if !matchHandleAlertSpace(rel.Spec.Policy.Scope.Space, space) {
			continue
		}
		compiled, err := e.cache.getOrCompile(rel)
		if err != nil {
			return nil, err
		}
		view := buildHandleAlertViewFieldView(alert, compiled.FieldBindings)

		for _, rule := range compiled.Rules {
			if !rule.Raw.IsEnabled() || rule.Handle == nil {
				continue
			}
			schedState, _ := policyv2.EvaluateSchedule(ctx, req.BKTenantID, rule.Schedule, evalAt, e.calendars)
			if schedState != policyv2.TriTrue {
				continue
			}
			targetState, _ := policyv2.EvaluateTarget(ctx, targetInput, rule.Target, e.targets)
			if targetState != policyv2.TriTrue {
				continue
			}
			alertState, _ := rule.Alert.Evaluate(ctx, policyv2.EvaluateContext{View: view})
			if alertState != policyv2.TriTrue {
				continue
			}

			matched = append(matched, convertCompiledHandleRule(rel, compiled, rule))
			// 单策略内按数组顺序命中首条规则即代表本策略参与全局五级仲裁。
			break
		}
	}
	return matched, nil
}

func matchHandleAlertSpace(policySpace, alertSpace string) bool {
	if policySpace == "" || policySpace == policyv2.GlobalSpace {
		return true
	}
	return policySpace == alertSpace
}

func convertCompiledHandleRule(
	rel policyv2.Release,
	compiled *policyv2.CompiledPolicy,
	rule policyv2.CompiledRule,
) handle.MatchedHandleRule {
	ht := rule.Handle.Raw
	out := handle.MatchedHandleRule{
		PolicyID:        rel.ID,
		PolicyVersion:   rel.Version,
		PolicyUpdatedAt: releaseUpdatedAt(rel),
		RuleID:          rule.Raw.ID,
		BindingsDigest:  compiled.BindingsDigest,
		Priority:        compiled.Summary.Priority,
		Action:          handle.ActionType(ht.Action),
		Reason:          ht.Reason,
		Assignees:       convertPolicyAssignees(ht.Assignees),
		Remark:          ht.Remark,
		TicketSystemID:  ht.TicketSystemID,
		TicketFlowID:    ht.TicketFlowID,
		HealFlowID:      ht.HealFlowID,
		Approvers:       convertPolicyAssignees(ht.Approvers),
		Params:          convertHandleParams(ht.Params),
		Notify:          convertHandleNotify(ht.Notify),
	}
	if ht.NeedApproval != nil {
		out.NeedApproval = *ht.NeedApproval
	}
	if ht.RetryTimes != nil {
		out.RetryTimes = *ht.RetryTimes
	}
	if ht.CloseAlertOnFinish != nil {
		out.CloseAlertOnFinish = *ht.CloseAlertOnFinish
	}
	return out
}

func convertPolicyAssignees(a *policyv2.Assignees) handle.AssigneeSelector {
	if a == nil {
		return handle.AssigneeSelector{}
	}
	return handle.AssigneeSelector{
		DutyGroups:  slices.Clone(a.DutyGroups),
		Users:       slices.Clone(a.Users),
		Groups:      slices.Clone(a.Groups),
		Departments: slices.Clone(a.Departments),
	}
}

func convertHandleParams(params map[string]any) map[string]string {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]string, len(params))
	for k, v := range params {
		if v == nil {
			continue
		}
		if s, ok := v.(string); ok {
			out[k] = s
			continue
		}
		if raw, err := json.Marshal(v); err == nil {
			out[k] = string(raw)
		} else {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func convertHandleNotify(n *policyv2.HandleNotify) handle.NotifyPlan {
	if n == nil {
		return handle.NotifyPlan{}
	}
	plan := handle.NotifyPlan{
		Scenes:  slices.Clone(n.Scenes),
		Methods: slices.Clone(n.Methods),
	}
	if n.DelaySeconds != nil {
		plan.DelaySeconds = *n.DelaySeconds
	}
	if n.NotResponseRemindMinutes != nil {
		plan.NotResponseRemindMinutes = *n.NotResponseRemindMinutes
	}
	if n.NotCloseRemindMinutes != nil {
		plan.NotCloseRemindMinutes = *n.NotCloseRemindMinutes
	}
	if len(n.Robots) > 0 {
		plan.Robots = make([]handle.RobotConfig, len(n.Robots))
		for i, r := range n.Robots {
			plan.Robots[i] = handle.RobotConfig{
				Channel: r.Channel,
				RobotID: r.RobotID,
				AtType:  r.AtType,
			}
		}
	}
	if n.Upgrade != nil {
		plan.Upgrade = &handle.UpgradePolicy{
			AfterMinutes: n.Upgrade.AfterMinutes,
			Assignees:    convertPolicyAssignees(n.Upgrade.Assignees),
		}
	}
	return plan
}

// AlertStoreAdapter 同时实现 handle.AlertViewReader 与 handle.AlertDisposalUpdater，
// 将 store.Repository + store.V2Store 直接适配给 handle.Orchestrator。
type AlertStoreAdapter struct {
	store Store
}

// NewAlertStoreAdapter 构造面向 Handle 的告警只读视图与处置写回适配器。
func NewAlertStoreAdapter(s Store) *AlertStoreAdapter {
	return &AlertStoreAdapter{store: s}
}

// GetAlertView 从仓储读取实时 Alert 并投影为 handle.AlertView 只读快照。
func (a *AlertStoreAdapter) GetAlertView(ctx context.Context, tenantID, alertID string) (handle.AlertView, error) {
	if a == nil || a.store == nil {
		return handle.AlertView{}, fmt.Errorf("%w: alert store adapter has nil store", ErrInvalidInput)
	}
	stored, err := a.store.GetAlert(ctx, tenantID, alertID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return handle.AlertView{}, fmt.Errorf("%w: %w", handle.ErrNotFound, err)
		}
		return handle.AlertView{}, fmt.Errorf("read alert %q: %w", alertID, err)
	}
	return domainAlertToHandleView(stored.Alert), nil
}

// UpdateAlertDisposal 按字段所有权调用 store.V2Store.UpdateAlertDisposal，仅更新 Alert.disposal 与 update_at。
func (a *AlertStoreAdapter) UpdateAlertDisposal(ctx context.Context, tenantID, alertID string, disposal handle.AlertDisposal) error {
	if a == nil || a.store == nil {
		return fmt.Errorf("%w: alert store adapter has nil store", ErrInvalidInput)
	}
	converted, err := handleDisposalToDomain(disposal)
	if err != nil {
		return err
	}
	if err := a.store.UpdateAlertDisposal(ctx, tenantID, alertID, converted); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: %w", handle.ErrNotFound, err)
		}
		return err
	}
	return nil
}

func domainAlertToHandleView(alert domain.Alert) handle.AlertView {
	obj := alert.Object
	if obj == "" {
		obj = firstNonEmpty(alert.SubjectName, alert.SubjectID)
	}
	view := handle.AlertView{
		BKTenantID:    alert.BKTenantID,
		AlertID:       alert.AlertID,
		Space:         strconv.FormatInt(alert.BKBizID, 10),
		BKBizID:       alert.BKBizID,
		Status:        string(alert.Status),
		ResponseState: string(alert.ResponseState),
		Severity:      alert.Severity,
		Title:         alert.Title,
		Content:       alert.Content,
		Object:        obj,
		ModelID:       alertModelID(alert),
		ModelInstID:   alertModelInstID(alert),
		SourceName:    alert.SourceName,
		EventSourceID: alert.EventSourceID,
		Dimensions:    unpackDimensionMap(alert.Dimensions),
		Labels:        unpackDimensionMap(alert.Labels),
		ExtraData:     decodeJSONObject(alert.ExtraData),
		UpdatedAt:     alert.UpdateAt,
	}
	if alert.Disposal != nil {
		view.Disposal = domainDisposalToHandle(alert.Disposal)
	}
	return view
}

func handleDisposalToDomain(d handle.AlertDisposal) (domain.AlertDisposal, error) {
	out := domain.AlertDisposal{
		Status:       domain.AlertDisposalStatus(d.Status),
		Action:       string(d.Action),
		PolicyID:     d.PolicyID,
		Assignees:    slices.Clone(d.Assignees),
		Responder:    d.Responder,
		TicketID:     d.TicketID,
		HealTaskID:   d.HealTaskID,
		NotifyStatus: d.NotifyStatus,
		UpdatedAt:    d.UpdatedAt,
	}
	summaryMap := make(map[string]any, 3)
	if strings.TrimSpace(d.Summary) != "" {
		summaryMap["text"] = d.Summary
	}
	if strings.TrimSpace(d.TicketURL) != "" {
		summaryMap["ticket_url"] = d.TicketURL
	}
	if strings.TrimSpace(d.ApprovalRecordID) != "" {
		summaryMap["approval_record_id"] = d.ApprovalRecordID
	}
	if len(summaryMap) > 0 {
		out.Summary = make(domain.JSONObject, len(summaryMap))
		for k, v := range summaryMap {
			raw, err := json.Marshal(v)
			if err != nil {
				return domain.AlertDisposal{}, fmt.Errorf("marshal disposal summary.%s: %w", k, err)
			}
			out.Summary[k] = raw
		}
	}
	return out, nil
}

func domainDisposalToHandle(d *domain.AlertDisposal) *handle.AlertDisposal {
	if d == nil {
		return nil
	}
	out := &handle.AlertDisposal{
		Status:       handle.DisposalStatus(d.Status),
		Action:       handle.ActionType(d.Action),
		PolicyID:     d.PolicyID,
		Assignees:    slices.Clone(d.Assignees),
		Responder:    d.Responder,
		TicketID:     d.TicketID,
		HealTaskID:   d.HealTaskID,
		NotifyStatus: d.NotifyStatus,
		UpdatedAt:    d.UpdatedAt,
	}
	if len(d.Summary) > 0 {
		decoded := decodeJSONObject(d.Summary)
		if text, ok := decoded["text"].(string); ok {
			out.Summary = text
		}
		if url, ok := decoded["ticket_url"].(string); ok {
			out.TicketURL = url
		}
		if approvalID, ok := decoded["approval_record_id"].(string); ok {
			out.ApprovalRecordID = approvalID
		}
	}
	return out
}
