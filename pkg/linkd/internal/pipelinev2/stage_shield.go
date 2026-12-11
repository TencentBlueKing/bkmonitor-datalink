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

type shieldMatch struct {
	matched     bool
	policyID    string
	ruleID      string
	reason      string
	addTags     []string
	nextCheckAt time.Time
}

// evaluateShieldAt 基于 Alert 视图与给定评估时刻，按 updated_at DESC, id ASC 命中首条启用的 AlertShieldPolicy。
func (e *Engine) evaluateShieldAt(
	ctx context.Context,
	alert domain.Alert,
	evalAt time.Time,
) (shieldMatch, error) {
	snap, err := e.catalog.ListActiveReleases(ctx, alert.BKTenantID, policyv2.KindShield)
	if err != nil {
		return shieldMatch{}, fmt.Errorf("load shield policies: %w", err)
	}
	return e.matchShieldReleases(ctx, alert, evalAt, snap.Releases)
}

func (e *Engine) matchShieldReleases(
	ctx context.Context,
	alert domain.Alert,
	evalAt time.Time,
	releases []policyv2.Release,
) (shieldMatch, error) {
	candidates := make([]policyv2.Release, 0, len(releases))
	for _, rel := range releases {
		if rel.Deleted || rel.Spec == nil || !rel.Spec.Policy.Metadata.IsEnabled() {
			continue
		}
		if !matchSpaceScope(rel.Spec.Policy.Scope.Space, alert.BKBizID) {
			continue
		}
		candidates = append(candidates, rel)
	}
	sortReleasesByUpdatedAtDescIDASC(candidates)

	targetInput := policyv2.TargetMatchInput{
		TenantID:   alert.BKTenantID,
		Space:      strconv.FormatInt(alert.BKBizID, 10),
		ModelID:    alertModelID(alert),
		InstanceID: alertModelInstID(alert),
	}

	for _, rel := range candidates {
		compiled, err := e.cache.getOrCompile(rel)
		if err != nil {
			return shieldMatch{}, err
		}
		view := buildAlertFieldView(&alert, compiled.FieldBindings)

		for _, rule := range compiled.Rules {
			if !rule.Raw.IsEnabled() || rule.Shield == nil {
				continue
			}
			schedState, _ := policyv2.EvaluateSchedule(ctx, alert.BKTenantID, rule.Schedule, evalAt, e.calendars)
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

			nextCheck := computeNextShieldCheckAt(rule.Raw.When.Schedule, compiled.Location, evalAt)
			return shieldMatch{
				matched:     true,
				policyID:    rel.ID,
				ruleID:      rule.Raw.ID,
				reason:      rule.Shield.Reason,
				addTags:     slices.Clone(rule.Shield.AddTags),
				nextCheckAt: nextCheck,
			}, nil
		}
	}
	return shieldMatch{}, nil
}

// applyShieldToAlert 将命中的屏蔽策略写入 Alert 的 ResponseState、Shield 与去重后的 PolicyTagKeys。
func applyShieldToAlert(alert *domain.Alert, m shieldMatch) {
	checkAt := m.nextCheckAt.Round(0).UTC()
	alert.ResponseState = domain.AlertResponseStateMasking
	alert.Shield = domain.AlertShield{
		State:       "masking",
		Active:      true,
		PolicyID:    m.policyID,
		Reason:      m.reason,
		NextCheckAt: &checkAt,
	}
	if len(m.addTags) > 0 {
		alert.PolicyTagKeys = mergeUniqueStringSlices(alert.PolicyTagKeys, m.addTags)
	}
}

// RecheckShields 扫描指定租户下所有活跃且处于 masking 状态的告警，按最新已发布 AlertShieldPolicy 重算；
// 若策略已停用、删除或当前时刻 now 已超出屏蔽时间窗且告警仍处于 active，则原子解除屏蔽
// （ResponseState = active, Shield.Active = false, Shield.State = ""）并自动续走 Convergence → Handle。
func (e *Engine) RecheckShields(ctx context.Context, bkTenantID string, now time.Time) (RecheckShieldsResult, error) {
	if err := domain.ValidateIdentityPart("bk_tenant_id", bkTenantID, 64); err != nil {
		return RecheckShieldsResult{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if now.IsZero() {
		now = e.clock().UTC()
	} else {
		now = now.Round(0).UTC()
	}

	snap, err := e.catalog.ListActiveReleases(ctx, bkTenantID, policyv2.KindShield)
	if err != nil {
		return RecheckShieldsResult{}, fmt.Errorf("recheck shields load policies: %w", err)
	}

	var result RecheckShieldsResult
	searchAfter := ""
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		page, err := e.store.SearchAlertsV2(ctx, store.AlertSearchV2Query{
			BKTenantID:     bkTenantID,
			Statuses:       []domain.AlertStatus{domain.AlertStatusActive},
			ResponseStates: []domain.AlertResponseState{domain.AlertResponseStateMasking},
			SearchAfter:    searchAfter,
			Limit:          store.MaxPageSize,
		})
		if err != nil {
			return result, fmt.Errorf("recheck shields search alerts: %w", err)
		}

		for _, item := range page.Items {
			result.Scanned++
			reopened, converged, triggered, err := e.recheckSingleShieldAlert(ctx, item, snap.Releases, now)
			if err != nil {
				return result, err
			}
			if !reopened {
				result.KeptMasked++
				continue
			}
			result.Reopened++
			result.AlertIDs = append(result.AlertIDs, item.Alert.AlertID)
			if converged {
				result.Converged++
			}
			if triggered {
				result.Triggered++
			}
		}

		if page.NextSearchAfter == "" {
			break
		}
		searchAfter = page.NextSearchAfter
	}
	return result, nil
}

func (e *Engine) recheckSingleShieldAlert(
	ctx context.Context,
	stored store.StoredAlert,
	releases []policyv2.Release,
	now time.Time,
) (reopened, converged, triggered bool, err error) {
	// 读取实时权威状态，避免对已恢复或已解除屏蔽的旧快照重复重开。
	current, err := e.store.GetAlert(ctx, stored.Alert.BKTenantID, stored.Alert.AlertID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, false, false, nil
		}
		return false, false, false, fmt.Errorf("recheck read alert %q: %w", stored.Alert.AlertID, err)
	}
	if current.Alert.Status != domain.AlertStatusActive || current.Alert.ResponseState != domain.AlertResponseStateMasking {
		return false, false, false, nil
	}

	match, err := e.matchShieldReleases(ctx, current.Alert, now, releases)
	if err != nil {
		return false, false, false, err
	}
	if match.matched {
		return false, false, false, nil
	}

	prevPolicyID := current.Alert.Shield.PolicyID
	updated := current.Alert.Clone()
	updated.Revision = current.Alert.Revision + 1
	updated.ResponseState = domain.AlertResponseStateActive
	updated.Shield = domain.AlertShield{
		Active: false,
		State:  "",
	}
	updated.UpdateAt = nextAlertTimestamp(current.Alert.UpdateAt, now)

	reopenedStored, err := e.store.CompareAndSetAlert(ctx, updated.BKTenantID, updated.AlertID, current.Version, updated)
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			return false, false, false, nil
		}
		return false, false, false, fmt.Errorf("reopen shielded alert %q: %w", updated.AlertID, err)
	}

	// 解除屏蔽后自动续走 Convergence → Handle（cause = shield_reopened / unshielded）。
	convRes, convStored, err := e.runConvergenceStage(ctx, reopenedStored, now)
	if err != nil {
		return true, false, false, err
	}
	if convRes.converged {
		return true, true, false, nil
	}

	actionID := buildActionID(
		convStored.Alert.BKTenantID,
		convStored.Alert.AlertID,
		"shield_reopened",
		prevPolicyID,
		strconv.FormatInt(reopenedStored.Alert.Revision, 10),
	)
	if _, err := e.admitAndEmitTrigger(
		ctx,
		convStored,
		"system_operation",
		actionID,
		handle.TriggerCauseUnshielded,
		now,
	); err != nil {
		return true, false, false, err
	}
	return true, false, true, nil
}

// computeNextShieldCheckAt 根据命中规则的 schedule.windows 计算当前生效时段的结束时刻，作为定时复查锚点。
func computeNextShieldCheckAt(spec *policyv2.ScheduleSpec, loc *time.Location, at time.Time) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	if spec == nil || len(spec.Windows) == 0 {
		return at.UTC().Add(time.Minute)
	}
	local := at.In(loc)
	tod := time.Duration(local.Hour())*time.Hour +
		time.Duration(local.Minute())*time.Minute +
		time.Duration(local.Second())*time.Second +
		time.Duration(local.Nanosecond())
	isoWeekday := goWeekdayToISO(local.Weekday())
	dayOfMonth := local.Day()
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)

	var latestEnd time.Time
	updateLatest := func(candidate time.Time) {
		c := candidate.UTC()
		if latestEnd.IsZero() || c.After(latestEnd) {
			latestEnd = c
		}
	}

	for _, w := range spec.Windows {
		switch w.Type {
		case policyv2.WindowOnce:
			startAt, errS := parseTimestampInLoc(w.StartAt, loc)
			endAt, errE := parseTimestampInLoc(w.EndAt, loc)
			if errS == nil && errE == nil && !at.Before(startAt) && !at.After(endAt) {
				updateLatest(endAt)
			}
		case policyv2.WindowDaily:
			startTOD, errS := parseClockOfDay(w.StartTime)
			endTOD, errE := parseClockOfDay(w.EndTime)
			if errS == nil && errE == nil && tod >= startTOD && tod <= endTOD {
				updateLatest(dayStart.Add(endTOD))
			}
		case policyv2.WindowWeekly:
			if !slices.Contains(w.DaysOfWeek, isoWeekday) {
				continue
			}
			startTOD, errS := parseClockOfDay(w.StartTime)
			endTOD, errE := parseClockOfDay(w.EndTime)
			if errS == nil && errE == nil && tod >= startTOD && tod <= endTOD {
				updateLatest(dayStart.Add(endTOD))
			}
		case policyv2.WindowMonthly:
			if !slices.Contains(w.DaysOfMonth, dayOfMonth) {
				continue
			}
			startTOD, errS := parseClockOfDay(w.StartTime)
			endTOD, errE := parseClockOfDay(w.EndTime)
			if errS == nil && errE == nil && tod >= startTOD && tod <= endTOD {
				updateLatest(dayStart.Add(endTOD))
			}
		}
	}

	if latestEnd.IsZero() {
		return at.UTC().Add(time.Minute)
	}
	return latestEnd
}

func parseTimestampInLoc(raw string, loc *time.Location) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	return time.ParseInLocation("2006-01-02T15:04:05", s, loc)
}

func parseClockOfDay(raw string) (time.Duration, error) {
	t, err := time.Parse("15:04:05", strings.TrimSpace(raw))
	if err != nil {
		return 0, err
	}
	return time.Duration(t.Hour())*time.Hour +
		time.Duration(t.Minute())*time.Minute +
		time.Duration(t.Second())*time.Second, nil
}

func goWeekdayToISO(wd time.Weekday) int {
	if wd == time.Sunday {
		return 7
	}
	return int(wd)
}
