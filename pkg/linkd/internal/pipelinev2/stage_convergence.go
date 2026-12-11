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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/policyv2"
	"linkd/internal/store"
)

type convergenceOutcome struct {
	converged      bool
	primaryAlertID string
	policyID       string
	ruleID         string
	scheme         policyv2.ConvergenceSchemeType
}

// runConvergenceStage 执行 Stage 4（Convergence v2）：对未屏蔽且活跃的 Alert 按
// updated_at DESC -> 方案序（custom_dependency -> cmdb_dependency -> aggregate）-> id ASC
// 逐条尝试收敛，绑定到真实有效主告警即停止；子告警更新为 converging 并递增主告警 ChildCount，不触发 Handle。
func (e *Engine) runConvergenceStage(
	ctx context.Context,
	stored store.StoredAlert,
	now time.Time,
) (convergenceOutcome, store.StoredAlert, error) {
	alert := stored.Alert
	if alert.Status != domain.AlertStatusActive ||
		alert.Shield.Active ||
		alert.ResponseState == domain.AlertResponseStateMasking ||
		alert.ResponseState == domain.AlertResponseStateConverging {
		return convergenceOutcome{}, stored, nil
	}

	snap, err := e.catalog.ListActiveReleases(ctx, alert.BKTenantID, policyv2.KindConvergence)
	if err != nil {
		return convergenceOutcome{}, stored, fmt.Errorf("load convergence policies: %w", err)
	}

	candidates := make([]policyv2.Release, 0, len(snap.Releases))
	for _, rel := range snap.Releases {
		if rel.Deleted || rel.Spec == nil || !rel.Spec.Policy.Metadata.IsEnabled() {
			continue
		}
		if !matchSpaceScope(rel.Spec.Policy.Scope.Space, alert.BKBizID) {
			continue
		}
		candidates = append(candidates, rel)
	}
	if len(candidates) == 0 {
		return convergenceOutcome{}, stored, nil
	}
	sortConvergenceReleases(candidates)

	targetInput := policyv2.TargetMatchInput{
		TenantID:   alert.BKTenantID,
		Space:      strconv.FormatInt(alert.BKBizID, 10),
		ModelID:    alertModelID(alert),
		InstanceID: alertModelInstID(alert),
	}

	for _, rel := range candidates {
		compiled, err := e.cache.getOrCompile(rel)
		if err != nil {
			return convergenceOutcome{}, stored, err
		}
		childView := buildAlertFieldView(&alert, compiled.FieldBindings)

		for _, rule := range compiled.Rules {
			if !rule.Raw.IsEnabled() || rule.Convergence == nil {
				continue
			}
			schedState, _ := policyv2.EvaluateSchedule(ctx, alert.BKTenantID, rule.Schedule, now, e.calendars)
			if schedState != policyv2.TriTrue {
				continue
			}
			targetState, _ := policyv2.EvaluateTarget(ctx, targetInput, rule.Target, e.targets)
			if targetState != policyv2.TriTrue {
				continue
			}
			if rule.Alert != nil {
				alertState, _ := rule.Alert.Evaluate(ctx, policyv2.EvaluateContext{View: childView})
				if alertState != policyv2.TriTrue {
					continue
				}
			}

			primaryID, found, err := e.matchConvergencePrimary(ctx, rel, compiled, rule, alert, childView, now)
			if err != nil {
				return convergenceOutcome{}, stored, err
			}
			if !found {
				continue
			}

			updatedChild, bound, err := e.bindConvergencePair(ctx, primaryID, stored, rel.ID, rule.Convergence.Type, now)
			if err != nil {
				return convergenceOutcome{}, stored, err
			}
			if !bound {
				continue
			}
			return convergenceOutcome{
				converged:      true,
				primaryAlertID: primaryID,
				policyID:       rel.ID,
				ruleID:         rule.Raw.ID,
				scheme:         rule.Convergence.Type,
			}, updatedChild, nil
		}
	}

	return convergenceOutcome{}, stored, nil
}

func (e *Engine) matchConvergencePrimary(
	ctx context.Context,
	rel policyv2.Release,
	compiled *policyv2.CompiledPolicy,
	rule policyv2.CompiledRule,
	child domain.Alert,
	childView *policyv2.FieldView,
	now time.Time,
) (string, bool, error) {
	conv := rule.Convergence
	switch conv.Type {
	case policyv2.SchemeCustomDependency:
		return e.matchCustomDependencyPrimary(ctx, compiled, conv, child, childView)
	case policyv2.SchemeCMDBDependency:
		return e.matchCMDBDependencyPrimary(ctx, compiled, conv, child, childView)
	case policyv2.SchemeAggregate:
		return e.matchAggregatePrimary(ctx, rel, rule, conv, child, childView, now)
	default:
		return "", false, nil
	}
}

func (e *Engine) matchCustomDependencyPrimary(
	ctx context.Context,
	compiled *policyv2.CompiledPolicy,
	conv *policyv2.CompiledConvergenceThen,
	child domain.Alert,
	childView *policyv2.FieldView,
) (string, bool, error) {
	primaries, err := e.searchActivePrimaryCandidates(ctx, child, conv.Window)
	if err != nil {
		return "", false, err
	}
	for _, prim := range primaries {
		if !isEligiblePrimary(compiled.Policy.Scope.Space, prim, child, conv.Window) {
			continue
		}
		pView := buildAlertFieldView(&prim, compiled.FieldBindings)
		ps, _ := conv.PrimaryAlert.Evaluate(ctx, policyv2.EvaluateContext{View: pView})
		if ps != policyv2.TriTrue {
			continue
		}
		cs, _ := conv.ChildAlert.Evaluate(ctx, policyv2.EvaluateContext{View: childView, Primary: pView})
		if cs == policyv2.TriTrue {
			return prim.AlertID, true, nil
		}
	}
	return "", false, nil
}

func (e *Engine) matchCMDBDependencyPrimary(
	ctx context.Context,
	compiled *policyv2.CompiledPolicy,
	conv *policyv2.CompiledConvergenceThen,
	child domain.Alert,
	childView *policyv2.FieldView,
) (string, bool, error) {
	childModel := alertModelID(child)
	childInst := alertModelInstID(child)
	if childModel == "" || childInst == "" {
		return "", false, nil
	}

	matchedBranches := make([]policyv2.CompiledCMDBTarget, 0, len(conv.Targets))
	for _, tgt := range conv.Targets {
		if tgt.Model != childModel {
			continue
		}
		cs, _ := tgt.Alert.Evaluate(ctx, policyv2.EvaluateContext{View: childView})
		if cs == policyv2.TriTrue {
			matchedBranches = append(matchedBranches, tgt)
		}
	}
	if len(matchedBranches) == 0 || e.cmdbRelations == nil {
		return "", false, nil
	}

	primaries, err := e.searchActivePrimaryCandidates(ctx, child, conv.Window)
	if err != nil {
		return "", false, err
	}
	for _, prim := range primaries {
		if !isEligiblePrimary(compiled.Policy.Scope.Space, prim, child, conv.Window) {
			continue
		}
		primModel := alertModelID(prim)
		primInst := alertModelInstID(prim)
		if primModel != conv.PrimaryModel || primInst == "" {
			continue
		}
		pView := buildAlertFieldView(&prim, compiled.FieldBindings)
		ps, _ := conv.PrimaryAlert.Evaluate(ctx, policyv2.EvaluateContext{View: pView})
		if ps != policyv2.TriTrue {
			continue
		}
		for _, branch := range matchedBranches {
			linked, err := e.cmdbRelations.HasRelation(ctx, child.BKTenantID, policyv2.CMDBRelationEdge{
				PrimaryModel:      primModel,
				PrimaryInstanceID: primInst,
				AsstID:            branch.AsstID,
				TargetModel:       childModel,
				TargetInstanceID:  childInst,
			})
			if err != nil {
				return "", false, fmt.Errorf("cmdb relation lookup: %w", err)
			}
			if linked {
				return prim.AlertID, true, nil
			}
		}
	}
	return "", false, nil
}

func (e *Engine) matchAggregatePrimary(
	ctx context.Context,
	rel policyv2.Release,
	rule policyv2.CompiledRule,
	conv *policyv2.CompiledConvergenceThen,
	child domain.Alert,
	childView *policyv2.FieldView,
	now time.Time,
) (string, bool, error) {
	groupKey, ok := computeTypedAggregateGroupKey(conv.GroupBy, childView)
	if !ok {
		// 任一 groupBy 字段缺失、null、空白或空集合时直接跳过聚合，绝不兜底聚成一组。
		return "", false, nil
	}

	electAt := child.BeginAt
	if electAt.IsZero() {
		electAt = now
	}
	req := AggregateElectRequest{
		TenantID:      child.BKTenantID,
		PolicyID:      rel.ID,
		PolicyVersion: rel.Version,
		RuleID:        rule.Raw.ID,
		GroupKey:      groupKey,
		AlertID:       child.AlertID,
		At:            electAt,
		Window:        conv.Window,
	}

	for attempt := 0; attempt < 2; attempt++ {
		res, err := e.windows.ElectAggregatePrimary(ctx, req)
		if err != nil {
			return "", false, fmt.Errorf("elect aggregate primary: %w", err)
		}
		if res.IsPrimary || res.PrimaryAlertID == child.AlertID {
			// 本告警被选为首个有效主告警，不收敛为子告警，继续放行至 Handle。
			return "", false, nil
		}

		// 验证已选出的主告警在仓储中仍然真实存在且处于活跃未屏蔽、非子告警状态。
		primStored, err := e.store.GetAlert(ctx, child.BKTenantID, res.PrimaryAlertID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				_ = e.windows.InvalidateAggregatePrimary(ctx, req, res.PrimaryAlertID)
				continue
			}
			return "", false, fmt.Errorf("verify aggregate primary %q: %w", res.PrimaryAlertID, err)
		}
		if isEligiblePrimary(rel.Spec.Policy.Scope.Space, primStored.Alert, child, conv.Window) {
			return primStored.Alert.AlertID, true, nil
		}

		// 旧主告警已终结或不再有效：CAS 清除旧主占位并重试选主一次。
		_ = e.windows.InvalidateAggregatePrimary(ctx, req, res.PrimaryAlertID)
	}
	return "", false, nil
}

// bindConvergencePair 原子绑定真实主告警与子告警：先递增主告警 ChildCount，再将子告警置为 converging。
// 若主告警在并发竞争中已关闭或变为子告警，则放弃本次绑定并返回 bound=false 以便继续查找其他候选。
func (e *Engine) bindConvergencePair(
	ctx context.Context,
	primaryAlertID string,
	childStored store.StoredAlert,
	policyID string,
	scheme policyv2.ConvergenceSchemeType,
	now time.Time,
) (store.StoredAlert, bool, error) {
	if primaryAlertID == "" || primaryAlertID == childStored.Alert.AlertID {
		return childStored, false, nil
	}

	primaryUpdated := false
	for attempt := 0; attempt < defaultMaxCASRetries; attempt++ {
		primStored, err := e.store.GetAlert(ctx, childStored.Alert.BKTenantID, primaryAlertID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return childStored, false, nil
			}
			return childStored, false, fmt.Errorf("read convergence primary %q: %w", primaryAlertID, err)
		}
		if primStored.Alert.Status != domain.AlertStatusActive ||
			primStored.Alert.Shield.Active ||
			primStored.Alert.ResponseState == domain.AlertResponseStateMasking ||
			(primStored.Alert.Convergence != nil && primStored.Alert.Convergence.Role == "child") {
			return childStored, false, nil
		}

		nextPrim := primStored.Alert.Clone()
		nextPrim.Revision = primStored.Alert.Revision + 1
		nextPrim.UpdateAt = nextAlertTimestamp(primStored.Alert.UpdateAt, now)
		if nextPrim.Convergence == nil {
			nextPrim.Convergence = &domain.AlertConvergence{}
		}
		nextPrim.Convergence.State = "primary"
		nextPrim.Convergence.Role = "primary"
		if nextPrim.Convergence.PolicyID == "" {
			nextPrim.Convergence.PolicyID = policyID
		}
		if nextPrim.Convergence.Scheme == "" {
			nextPrim.Convergence.Scheme = string(scheme)
		}
		nextPrim.Convergence.ChildCount++

		_, err = e.store.CompareAndSetAlert(ctx, nextPrim.BKTenantID, nextPrim.AlertID, primStored.Version, nextPrim)
		if err == nil {
			primaryUpdated = true
			break
		}
		if errors.Is(err, store.ErrVersionConflict) {
			continue
		}
		return childStored, false, fmt.Errorf("update convergence primary %q: %w", primaryAlertID, err)
	}
	if !primaryUpdated {
		return childStored, false, nil
	}

	nextChild := childStored.Alert.Clone()
	nextChild.Revision = childStored.Alert.Revision + 1
	nextChild.UpdateAt = nextAlertTimestamp(childStored.Alert.UpdateAt, now)
	nextChild.ResponseState = domain.AlertResponseStateConverging
	nextChild.Convergence = &domain.AlertConvergence{
		State:          "converging",
		Role:           "child",
		PrimaryAlertID: primaryAlertID,
		PolicyID:       policyID,
		Scheme:         string(scheme),
	}
	updatedChild, err := e.store.CompareAndSetAlert(ctx, nextChild.BKTenantID, nextChild.AlertID, childStored.Version, nextChild)
	if err != nil {
		return childStored, false, fmt.Errorf("update convergence child %q: %w", nextChild.AlertID, err)
	}
	return updatedChild, true, nil
}

func (e *Engine) searchActivePrimaryCandidates(
	ctx context.Context,
	child domain.Alert,
	window time.Duration,
) ([]domain.Alert, error) {
	beginFrom := child.BeginAt.Add(-window)
	beginTo := child.BeginAt
	out := make([]domain.Alert, 0)
	searchAfter := ""

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := e.store.SearchAlertsV2(ctx, store.AlertSearchV2Query{
			BKTenantID:     child.BKTenantID,
			Statuses:       []domain.AlertStatus{domain.AlertStatusActive},
			ResponseStates: []domain.AlertResponseState{domain.AlertResponseStateActive},
			BeginFrom:      &beginFrom,
			BeginTo:        &beginTo,
			SearchAfter:    searchAfter,
			Limit:          store.MaxPageSize,
		})
		if err != nil {
			return nil, fmt.Errorf("search convergence primary candidates: %w", err)
		}
		for _, item := range page.Items {
			out = append(out, item.Alert)
		}
		if page.NextSearchAfter == "" {
			break
		}
		searchAfter = page.NextSearchAfter
	}

	// 按最早业务开始时间升序、再按稳定 AlertID 升序排列，确保同窗多主候选的确定性选主。
	slices.SortFunc(out, func(a, b domain.Alert) int {
		if !a.BeginAt.Equal(b.BeginAt) {
			if a.BeginAt.Before(b.BeginAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.AlertID, b.AlertID)
	})
	return out, nil
}

func isEligiblePrimary(policySpace string, prim, child domain.Alert, window time.Duration) bool {
	if prim.AlertID == "" || prim.AlertID == child.AlertID {
		return false
	}
	if prim.Status != domain.AlertStatusActive {
		return false
	}
	if prim.Shield.Active || prim.ResponseState == domain.AlertResponseStateMasking {
		return false
	}
	if prim.ResponseState == domain.AlertResponseStateConverging ||
		(prim.Convergence != nil && prim.Convergence.Role == "child") {
		return false
	}
	if !matchSpaceScope(policySpace, prim.BKBizID) {
		return false
	}
	diff := child.BeginAt.Sub(prim.BeginAt)
	if diff < 0 || diff > window {
		return false
	}
	return true
}

func sortConvergenceReleases(releases []policyv2.Release) {
	schemeRank := func(rel policyv2.Release) int {
		var st policyv2.ConvergenceSchemeType
		if rel.Compiled != nil && rel.Compiled.SchemeType != "" {
			st = policyv2.ConvergenceSchemeType(rel.Compiled.SchemeType)
		} else if rel.Spec != nil && len(rel.Spec.Policy.Spec.Rules) > 0 && rel.Spec.Policy.Spec.Rules[0].Then.Convergence != nil && rel.Spec.Policy.Spec.Rules[0].Then.Convergence.Scheme != nil {
			st = rel.Spec.Policy.Spec.Rules[0].Then.Convergence.Scheme.Type
		}
		switch st {
		case policyv2.SchemeCustomDependency:
			return 1
		case policyv2.SchemeCMDBDependency:
			return 2
		case policyv2.SchemeAggregate:
			return 3
		default:
			return 9
		}
	}

	slices.SortFunc(releases, func(a, b policyv2.Release) int {
		ua := releaseUpdatedAt(a)
		ub := releaseUpdatedAt(b)
		if !ua.Equal(ub) {
			if ua.After(ub) {
				return -1
			}
			return 1
		}
		if ra, rb := schemeRank(a), schemeRank(b); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// computeTypedAggregateGroupKey 按配置顺序为 groupBy 字段计算类型安全的确定性分组摘要。
// 任一字段缺失、null、空白字符串、空切片或空 map 均返回 false；严格区分 0、false 与字符串 "0"。
func computeTypedAggregateGroupKey(groupBy []string, view *policyv2.FieldView) (string, bool) {
	if len(groupBy) == 0 || view == nil {
		return "", false
	}
	parts := make([]string, 0, len(groupBy))
	for _, field := range groupBy {
		val, exists, err := view.Get(field)
		if err != nil || !exists {
			return "", false
		}
		encoded, ok := encodeTypedGroupValue(val)
		if !ok {
			return "", false
		}
		parts = append(parts, field+"="+encoded)
	}
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

func encodeTypedGroupValue(val any) (string, bool) {
	if val == nil {
		return "", false
	}
	switch v := val.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return "", false
		}
		return "str:" + v, true
	case bool:
		return "bool:" + strconv.FormatBool(v), true
	case int:
		return "num:" + strconv.FormatInt(int64(v), 10), true
	case int64:
		return "num:" + strconv.FormatInt(v, 10), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", false
		}
		return "num:" + strconv.FormatFloat(v, 'g', -1, 64), true
	case json.Number:
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		return "num:" + strconv.FormatFloat(f, 'g', -1, 64), true
	case []any:
		if len(v) == 0 {
			return "", false
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		return "arr:" + string(raw), true
	case []string:
		if len(v) == 0 {
			return "", false
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		return "arr:" + string(raw), true
	case map[string]any:
		if len(v) == 0 {
			return "", false
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		return "obj:" + string(raw), true
	default:
		raw, err := json.Marshal(v)
		if err != nil || len(raw) == 0 || string(raw) == "null" {
			return "", false
		}
		return fmt.Sprintf("val:%T:%s", v, string(raw)), true
	}
}
