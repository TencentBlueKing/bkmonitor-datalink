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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/policyv2"
	"linkd/internal/store"
)

var _ handle.CloseAlertClient = (*Engine)(nil)

// Engine 是 Linkd 2.0 端到端 Raw Alert → Alert 五阶段处理引擎，同时实现 handle.CloseAlertClient。
type Engine struct {
	store            Store
	catalog          PolicyCatalog
	windows          WindowState
	emitter          TriggerEmitter
	cmdb             policyv2.CMDBLookup
	cmdbRelations    policyv2.CMDBRelationProvider
	targets          policyv2.TargetResolver
	calendars        policyv2.CalendarProvider
	severityPriority map[string]int
	clock            func() time.Time
	logger           *slog.Logger
	cache            *compiledPolicyCache
}

// NewEngine 校验核心依赖并构造 Linkd 2.0 流水线引擎。
func NewEngine(deps Dependencies) (*Engine, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	if deps.Catalog == nil {
		return nil, fmt.Errorf("%w: policy catalog is required", ErrInvalidInput)
	}
	windows := deps.Windows
	if windows == nil {
		windows = NewMemoryWindowState()
	}
	clock := deps.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	prio := defaultSeverityPriority()
	if len(deps.SeverityPriority) > 0 {
		maps.Copy(prio, deps.SeverityPriority)
	}

	return &Engine{
		store:            deps.Store,
		catalog:          deps.Catalog,
		windows:          windows,
		emitter:          deps.Emitter,
		cmdb:             deps.CMDB,
		cmdbRelations:    deps.CMDBRelations,
		targets:          deps.Targets,
		calendars:        deps.Calendars,
		severityPriority: prio,
		clock:            clock,
		logger:           logger,
		cache:            newCompiledPolicyCache(),
	}, nil
}

// ProcessEvent 执行单条 Event 的完整 Linkd 2.0 五阶段处理流水线：
// Enrich v2 → 同指纹去重 / Suppression v2 → Shield v2 → Convergence v2 → Event 单次合并 CAS 写回 + Handle 触发发射。
func (e *Engine) ProcessEvent(ctx context.Context, input domain.Event) (ProcessResult, error) {
	if err := ctx.Err(); err != nil {
		return ProcessResult{}, err
	}
	if err := input.ValidateIdentity(); err != nil {
		return ProcessResult{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	storedEvent, err := e.loadOrCreateEvent(ctx, input)
	if err != nil {
		return ProcessResult{}, err
	}
	if storedEvent.Processing.State.Terminal() {
		return ProcessResult{
			Event:            storedEvent,
			EventState:       storedEvent.Processing.State,
			Outcome:          storedEvent.Processing.Outcome,
			ReasonCode:       storedEvent.Processing.ReasonCode,
			AlreadyProcessed: true,
			EnrichPolicyID:   storedEvent.Event.EnrichPolicyID,
			EnrichPolicyVer:  storedEvent.Event.EnrichPolicyVersion,
		}, nil
	}

	now := e.clock().Round(0).UTC()
	working := storedEvent.Event.Clone()
	primarySev, primaryAction, actionReason := e.resolvePrimaryEvaluation(working)

	// Stage 1: Enrich v2（cmdb -> normal），覆写本体并留存 RawOverrides 与 EnrichTrace。
	enrichOut, err := e.runEnrichStage(ctx, &working, primarySev, now)
	if err != nil {
		return ProcessResult{}, err
	}

	res := ProcessResult{
		EnrichPolicyID:  enrichOut.policyID,
		EnrichPolicyVer: enrichOut.policyVersion,
	}

	// Stage 2: 先查同 (bk_tenant_id, event_source_id, fingerprint) 活跃 Alert。
	activeStored, findErr := e.store.FindActiveAlert(ctx, store.ActiveAlertKey{
		BKTenantID:    working.BKTenantID,
		EventSourceID: working.EventSourceID,
		Fingerprint:   working.Fingerprint,
	})
	if findErr != nil && !errors.Is(findErr, store.ErrNotFound) {
		return ProcessResult{}, fmt.Errorf("find active alert: %w", findErr)
	}

	if findErr == nil {
		return e.processWithActiveAlert(ctx, storedEvent, working, activeStored, primarySev, primaryAction, actionReason, now, res)
	}
	return e.processWithoutActiveAlert(ctx, storedEvent, working, primarySev, primaryAction, now, res)
}

func (e *Engine) processWithActiveAlert(
	ctx context.Context,
	storedEvent store.StoredEvent,
	working domain.Event,
	activeStored store.StoredAlert,
	primarySev string,
	primaryAction domain.EventAction,
	actionReason string,
	now time.Time,
	res ProcessResult,
) (ProcessResult, error) {
	// 场景 A1：来源恢复/关闭终结活跃 Alert（同步执行屏蔽/收敛终态级联，不触发 Handle）。
	if primaryAction == domain.EventActionResolved || primaryAction == domain.EventActionClosed {
		closedStored, err := e.terminateAlertFromEvent(ctx, activeStored, working, primaryAction, actionReason, now)
		if err != nil {
			return ProcessResult{}, err
		}
		outcome := "alert_recovered"
		if primaryAction == domain.EventActionClosed {
			outcome = "alert_closed"
		}
		working.RelatedAlertIDs = []string{closedStored.Alert.AlertID}
		finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateAccepted, outcome, "", now)
		if err != nil {
			return ProcessResult{}, err
		}
		res.Event = finalEvent
		res.Alert = &closedStored
		res.EventState = domain.EventProcessStateAccepted
		res.Outcome = outcome
		res.AlertClosed = true
		return res, nil
	}

	// 场景 A2：严重度升级（原地更新 Severity/Content/LatestEventID；未屏蔽且未收敛时重走 Shield → Convergence → Handle）。
	if e.isSeverityUpgrade(activeStored.Alert.Severity, primarySev) {
		upgraded := activeStored.Alert.Clone()
		upgraded.Revision = activeStored.Alert.Revision + 1
		upgraded.Severity = primarySev
		if working.Content != "" {
			upgraded.Content = working.Content
		}
		upgraded.LatestEventID = working.EventID
		if working.OccurredAt.After(upgraded.LastOccurredAt) {
			upgraded.LastOccurredAt = working.OccurredAt
		}
		upgraded.UpdateAt = nextAlertTimestamp(activeStored.Alert.UpdateAt, now)

		currentStored, err := e.store.CompareAndSetAlert(ctx, upgraded.BKTenantID, upgraded.AlertID, activeStored.Version, upgraded)
		if err != nil {
			return ProcessResult{}, fmt.Errorf("upgrade active alert severity: %w", err)
		}
		res.AlertUpdated = true
		res.SeverityUpgraded = true

		// 仅对未屏蔽且未收敛的活动告警重新评估 Shield → Convergence → Handle。
		if !currentStored.Alert.Shield.Active &&
			currentStored.Alert.ResponseState != domain.AlertResponseStateMasking &&
			currentStored.Alert.ResponseState != domain.AlertResponseStateConverging {
			shieldMatch, err := e.evaluateShieldAt(ctx, currentStored.Alert, alertIngestedAt(currentStored.Alert))
			if err != nil {
				return ProcessResult{}, err
			}
			if shieldMatch.matched {
				shielded := currentStored.Alert.Clone()
				shielded.Revision = currentStored.Alert.Revision + 1
				shielded.UpdateAt = nextAlertTimestamp(currentStored.Alert.UpdateAt, now)
				applyShieldToAlert(&shielded, shieldMatch)
				currentStored, err = e.store.CompareAndSetAlert(ctx, shielded.BKTenantID, shielded.AlertID, currentStored.Version, shielded)
				if err != nil {
					return ProcessResult{}, fmt.Errorf("shield upgraded alert: %w", err)
				}
				res.Shielded = true
				res.ShieldPolicyID = shieldMatch.policyID
			} else {
				convOut, convStored, err := e.runConvergenceStage(ctx, currentStored, now)
				if err != nil {
					return ProcessResult{}, err
				}
				currentStored = convStored
				if convOut.converged {
					res.Converged = true
					res.PrimaryAlertID = convOut.primaryAlertID
					res.ConvergencePolicy = convOut.policyID
				} else {
					actionID := buildActionID(currentStored.Alert.BKTenantID, currentStored.Alert.AlertID, "severity_upgrade", working.EventID)
					trig, err := e.admitAndEmitTrigger(ctx, currentStored, "source_event", actionID, handle.TriggerCauseSeverityUpgraded, now)
					if err != nil {
						return ProcessResult{}, err
					}
					if trig != nil {
						res.TriggerEmitted = true
						res.Trigger = trig
					}
					// 重新读取最新 Alert 快照以包含更新后的 Admission。
					if latest, gerr := e.store.GetAlert(ctx, currentStored.Alert.BKTenantID, currentStored.Alert.AlertID); gerr == nil {
						currentStored = latest
					}
				}
			}
		}

		working.RelatedAlertIDs = []string{currentStored.Alert.AlertID}
		finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateAccepted, "severity_upgraded", "", now)
		if err != nil {
			return ProcessResult{}, err
		}
		res.Event = finalEvent
		res.Alert = &currentStored
		res.EventState = domain.EventProcessStateAccepted
		res.Outcome = "severity_upgraded"
		return res, nil
	}

	// 场景 A3：普通重复触发（更新 LatestEventID / LastOccurredAt / Content，不触发 Handle）。
	deduped := activeStored.Alert.Clone()
	deduped.Revision = activeStored.Alert.Revision + 1
	deduped.LatestEventID = working.EventID
	if working.OccurredAt.After(deduped.LastOccurredAt) {
		deduped.LastOccurredAt = working.OccurredAt
	}
	if working.Content != "" {
		deduped.Content = working.Content
	}
	deduped.UpdateAt = nextAlertTimestamp(activeStored.Alert.UpdateAt, now)

	updatedStored, err := e.store.CompareAndSetAlert(ctx, deduped.BKTenantID, deduped.AlertID, activeStored.Version, deduped)
	if err != nil {
		return ProcessResult{}, fmt.Errorf("deduplicate active alert: %w", err)
	}
	working.RelatedAlertIDs = []string{updatedStored.Alert.AlertID}
	finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateAccepted, "deduplicated", "", now)
	if err != nil {
		return ProcessResult{}, err
	}
	res.Event = finalEvent
	res.Alert = &updatedStored
	res.EventState = domain.EventProcessStateAccepted
	res.Outcome = "deduplicated"
	res.AlertUpdated = true
	return res, nil
}

func (e *Engine) processWithoutActiveAlert(
	ctx context.Context,
	storedEvent store.StoredEvent,
	working domain.Event,
	primarySev string,
	primaryAction domain.EventAction,
	now time.Time,
	res ProcessResult,
) (ProcessResult, error) {
	// 场景 B1：无活跃告警但收到恢复/关闭 -> 清理防抖窗并标为 orphaned。
	if primaryAction == domain.EventActionResolved || primaryAction == domain.EventActionClosed {
		if err := e.windows.ClearDebounce(ctx, working.BKTenantID, working.EventSourceID, working.Fingerprint); err != nil {
			return ProcessResult{}, fmt.Errorf("clear debounce window on orphan recovery: %w", err)
		}
		finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateOrphaned, "orphaned_recovery", "no_active_alert", now)
		if err != nil {
			return ProcessResult{}, err
		}
		res.Event = finalEvent
		res.EventState = domain.EventProcessStateOrphaned
		res.Outcome = "orphaned_recovery"
		res.ReasonCode = "no_active_alert"
		return res, nil
	}

	// 场景 B2：无活跃告警的新触发 -> 执行 Suppression v2 独占防抖。
	supDec, err := e.evaluateSuppression(ctx, &working, primarySev, now)
	if err != nil {
		return ProcessResult{}, err
	}
	res.SuppressionPolicy = supDec.policyID
	if supDec.suppressed {
		finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateSuppressed, "suppressed_by_debounce", "debounce_below_threshold", now)
		if err != nil {
			return ProcessResult{}, err
		}
		res.Event = finalEvent
		res.EventState = domain.EventProcessStateSuppressed
		res.Outcome = "suppressed_by_debounce"
		res.ReasonCode = "debounce_below_threshold"
		res.Suppressed = true
		return res, nil
	}

	// 达到防抖阈值或无策略匹配 -> 创建新 Alert（设置 IngestedAt = now、ResponseState = active 并继承丰富字段）。
	newAlert, err := buildNewAlertFromEvent(working, primarySev, now)
	if err != nil {
		return ProcessResult{}, err
	}

	// Stage 3: Shield v2（基于 Alert 视图与 Alert.IngestedAt）。
	shieldMatch, err := e.evaluateShieldAt(ctx, newAlert, newAlert.IngestedAt)
	if err != nil {
		return ProcessResult{}, err
	}
	if shieldMatch.matched {
		applyShieldToAlert(&newAlert, shieldMatch)
		res.Shielded = true
		res.ShieldPolicyID = shieldMatch.policyID
	}

	createRes, err := e.store.CreateAlert(ctx, newAlert)
	if err != nil {
		return ProcessResult{}, fmt.Errorf("create alert: %w", err)
	}
	currentStored := createRes.StoredAlert
	res.AlertCreated = createRes.Created

	outcome := "alert_created"
	if res.Shielded {
		outcome = "alert_shielded"
	} else {
		// Stage 4: Convergence v2（仅对未屏蔽活跃告警运行）。
		convOut, convStored, err := e.runConvergenceStage(ctx, currentStored, now)
		if err != nil {
			return ProcessResult{}, err
		}
		currentStored = convStored
		if convOut.converged {
			outcome = "alert_converged"
			res.Converged = true
			res.PrimaryAlertID = convOut.primaryAlertID
			res.ConvergencePolicy = convOut.policyID
		} else {
			// Stage 5: 放行记录 Admission 并发射 Handle Trigger。
			actionID := buildActionID(currentStored.Alert.BKTenantID, currentStored.Alert.AlertID, "activated", working.EventID)
			trig, err := e.admitAndEmitTrigger(ctx, currentStored, "source_event", actionID, handle.TriggerCauseActivated, now)
			if err != nil {
				return ProcessResult{}, err
			}
			if trig != nil {
				res.TriggerEmitted = true
				res.Trigger = trig
			}
			if latest, gerr := e.store.GetAlert(ctx, currentStored.Alert.BKTenantID, currentStored.Alert.AlertID); gerr == nil {
				currentStored = latest
			}
		}
	}

	// Stage 5: 单次 CAS 合并提交覆写后的 Event 本体 + RawOverrides + EnrichTrace + RelatedAlertIDs + Processing。
	working.RelatedAlertIDs = []string{currentStored.Alert.AlertID}
	finalEvent, err := e.commitEventResult(ctx, storedEvent, working, domain.EventProcessStateAccepted, outcome, "", now)
	if err != nil {
		return ProcessResult{}, err
	}
	res.Event = finalEvent
	res.Alert = &currentStored
	res.EventState = domain.EventProcessStateAccepted
	res.Outcome = outcome
	return res, nil
}

// CloseAlert 实现 handle.CloseAlertClient，将指定告警真实置为 closed 终态并执行屏蔽/收敛终态级联。
func (e *Engine) CloseAlert(ctx context.Context, cmd handle.CloseAlertCommand) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(cmd.BKTenantID) == "" || strings.TrimSpace(cmd.AlertID) == "" {
		return fmt.Errorf("%w: bk_tenant_id and alert_id are required", ErrInvalidInput)
	}

	now := e.clock().Round(0).UTC()
	var closedAlert domain.Alert
	closedNow := false

	for attempt := 0; attempt < defaultMaxCASRetries; attempt++ {
		stored, err := e.store.GetAlert(ctx, cmd.BKTenantID, cmd.AlertID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w: %w", handle.ErrNotFound, err)
			}
			return fmt.Errorf("close alert read %q: %w", cmd.AlertID, err)
		}
		if stored.Alert.Status.Terminal() {
			return nil
		}

		next := stored.Alert.Clone()
		next.Revision = stored.Alert.Revision + 1
		next.Status = domain.AlertStatusClosed
		endAt := now
		next.EndAt = &endAt
		next.UpdateAt = nextAlertTimestamp(stored.Alert.UpdateAt, now)

		endType, endOp := buildCloseEndMetadata(cmd)
		next.EndType = endType
		next.EndReason = truncateBytes(strings.TrimSpace(cmd.Reason), 256)
		if next.EndReason == "" {
			next.EndReason = "closed_by_handle"
		}
		next.EndOperation = endOp
		applyTerminalResponseTransition(&next)

		updated, err := e.store.CompareAndSetAlert(ctx, next.BKTenantID, next.AlertID, stored.Version, next)
		if err == nil {
			closedAlert = updated.Alert
			closedNow = true
			break
		}
		if errors.Is(err, store.ErrVersionConflict) {
			continue
		}
		return fmt.Errorf("close alert cas %q: %w", cmd.AlertID, err)
	}
	if !closedNow {
		return fmt.Errorf("close alert %q: exceeded CAS retry budget", cmd.AlertID)
	}

	_ = e.windows.ClearDebounce(ctx, closedAlert.BKTenantID, closedAlert.EventSourceID, closedAlert.Fingerprint)
	if closedAlert.Convergence != nil && closedAlert.Convergence.Role == "primary" {
		if err := e.cascadeCloseConvergedChildren(ctx, closedAlert.BKTenantID, closedAlert.AlertID, now); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) terminateAlertFromEvent(
	ctx context.Context,
	stored store.StoredAlert,
	event domain.Event,
	action domain.EventAction,
	actionReason string,
	now time.Time,
) (store.StoredAlert, error) {
	next := stored.Alert.Clone()
	next.Revision = stored.Alert.Revision + 1
	next.LatestEventID = event.EventID
	if event.OccurredAt.After(next.LastOccurredAt) {
		next.LastOccurredAt = event.OccurredAt
	}
	next.UpdateAt = nextAlertTimestamp(stored.Alert.UpdateAt, now)
	endAt := event.OccurredAt.Round(0).UTC()
	if endAt.IsZero() {
		endAt = now
	}
	next.EndAt = &endAt
	next.EndType = domain.AlertEndTypeSource
	if action == domain.EventActionClosed {
		next.Status = domain.AlertStatusClosed
		next.EndReason = truncateBytes(firstNonEmpty(actionReason, "source_closed"), 256)
	} else {
		next.Status = domain.AlertStatusRecovered
		next.EndReason = truncateBytes(firstNonEmpty(actionReason, "source_resolved"), 256)
	}
	applyTerminalResponseTransition(&next)

	updated, err := e.store.CompareAndSetAlert(ctx, next.BKTenantID, next.AlertID, stored.Version, next)
	if err != nil {
		return store.StoredAlert{}, fmt.Errorf("terminate active alert %q: %w", stored.Alert.AlertID, err)
	}

	_ = e.windows.ClearDebounce(ctx, updated.Alert.BKTenantID, updated.Alert.EventSourceID, updated.Alert.Fingerprint)
	if updated.Alert.Convergence != nil && updated.Alert.Convergence.Role == "primary" {
		if err := e.cascadeCloseConvergedChildren(ctx, updated.Alert.BKTenantID, updated.Alert.AlertID, now); err != nil {
			return updated, err
		}
	}
	return updated, nil
}

// applyTerminalResponseTransition 在告警进入 recovered/closed 终态时同步推进屏蔽与收敛终态：
// masking → masked（清空 active 与 NextCheckAt）；converging 子告警 → suppressed / converged（不动主告警）。
func applyTerminalResponseTransition(alert *domain.Alert) {
	if alert.ResponseState == domain.AlertResponseStateMasking || alert.Shield.Active {
		alert.ResponseState = domain.AlertResponseStateMasked
		alert.Shield.Active = false
		alert.Shield.State = "masked"
		alert.Shield.NextCheckAt = nil
		alert.Shield.Bindings = nil
	}
	if alert.ResponseState == domain.AlertResponseStateConverging ||
		(alert.Convergence != nil && alert.Convergence.Role == "child") {
		alert.ResponseState = domain.AlertResponseStateSuppressed
		if alert.Convergence != nil {
			alert.Convergence.State = "converged"
		}
	}
}

// cascadeCloseConvergedChildren 在收敛主告警终结后，有界分页收尾名下所有仍处于 converging 态的子告警，
// 将其统一置为 closed 终态、ResponseState = suppressed 且 Convergence.State = converged。
func (e *Engine) cascadeCloseConvergedChildren(ctx context.Context, tenantID, primaryAlertID string, now time.Time) error {
	searchAfter := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := e.store.SearchAlertsV2(ctx, store.AlertSearchV2Query{
			BKTenantID:     tenantID,
			Statuses:       []domain.AlertStatus{domain.AlertStatusActive},
			ResponseStates: []domain.AlertResponseState{domain.AlertResponseStateConverging},
			SearchAfter:    searchAfter,
			Limit:          store.MaxPageSize,
		})
		if err != nil {
			return fmt.Errorf("search converging children for primary %q: %w", primaryAlertID, err)
		}

		for _, child := range page.Items {
			if child.Alert.Convergence == nil || child.Alert.Convergence.PrimaryAlertID != primaryAlertID {
				continue
			}
			for attempt := 0; attempt < defaultMaxCASRetries; attempt++ {
				cur, gerr := e.store.GetAlert(ctx, tenantID, child.Alert.AlertID)
				if gerr != nil {
					if errors.Is(gerr, store.ErrNotFound) {
						break
					}
					return fmt.Errorf("read converging child %q: %w", child.Alert.AlertID, gerr)
				}
				if cur.Alert.Status.Terminal() {
					break
				}
				next := cur.Alert.Clone()
				next.Revision = cur.Alert.Revision + 1
				next.Status = domain.AlertStatusClosed
				endAt := now
				next.EndAt = &endAt
				next.EndType = domain.AlertEndTypeSystem
				next.EndReason = "convergence_primary_ended"
				next.UpdateAt = nextAlertTimestamp(cur.Alert.UpdateAt, now)
				next.ResponseState = domain.AlertResponseStateSuppressed
				if next.Convergence != nil {
					next.Convergence.State = "converged"
				}
				_, cerr := e.store.CompareAndSetAlert(ctx, next.BKTenantID, next.AlertID, cur.Version, next)
				if cerr == nil {
					break
				}
				if errors.Is(cerr, store.ErrVersionConflict) {
					continue
				}
				return fmt.Errorf("cascade close child %q: %w", cur.Alert.AlertID, cerr)
			}
		}

		if page.NextSearchAfter == "" {
			break
		}
		searchAfter = page.NextSearchAfter
	}
	return nil
}

func (e *Engine) admitAndEmitTrigger(
	ctx context.Context,
	stored store.StoredAlert,
	admissionCauseType string,
	actionID string,
	triggerCause handle.TriggerCause,
	now time.Time,
) (*handle.TriggerRequest, error) {
	admittedAt := now.Round(0).UTC()
	next := stored.Alert.Clone()
	next.Revision = stored.Alert.Revision + 1
	next.UpdateAt = nextAlertTimestamp(stored.Alert.UpdateAt, now)
	next.Admission = domain.AlertAdmission{
		AdmittedAt: &admittedAt,
		Severity:   next.Severity,
		CauseType:  admissionCauseType,
		CauseID:    actionID,
	}

	updated, err := e.store.CompareAndSetAlert(ctx, next.BKTenantID, next.AlertID, stored.Version, next)
	if err != nil {
		return nil, fmt.Errorf("record alert admission %q: %w", next.AlertID, err)
	}

	if e.emitter == nil {
		return nil, nil
	}
	req := handle.TriggerRequest{
		BKTenantID:   updated.Alert.BKTenantID,
		AlertID:      updated.Alert.AlertID,
		ActionID:     actionID,
		TriggerCause: triggerCause,
		EvaluatedAt:  admittedAt,
		AlertVersion: updated.Alert.Revision,
	}
	if err := e.emitter.EmitTrigger(ctx, req); err != nil {
		return nil, fmt.Errorf("emit handle trigger for alert %q: %w", updated.Alert.AlertID, err)
	}
	return &req, nil
}

func (e *Engine) commitEventResult(
	ctx context.Context,
	stored store.StoredEvent,
	working domain.Event,
	state domain.EventProcessState,
	outcome, reasonCode string,
	now time.Time,
) (store.StoredEvent, error) {
	processedAt := now.Round(0).UTC()
	proc := store.EventProcessing{
		State:       state,
		Outcome:     outcome,
		ReasonCode:  reasonCode,
		ProcessedAt: &processedAt,
	}
	updated, err := e.store.UpdateEventEnrichAndProcess(ctx, working, proc, stored.Version)
	if err != nil {
		return store.StoredEvent{}, fmt.Errorf("update event enrich and process %q: %w", working.EventID, err)
	}
	return updated, nil
}

func (e *Engine) loadOrCreateEvent(ctx context.Context, input domain.Event) (store.StoredEvent, error) {
	stored, err := e.store.GetEvent(ctx, input.BKTenantID, input.EventID)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.StoredEvent{}, fmt.Errorf("get event %q: %w", input.EventID, err)
	}

	prepared := input.Clone()
	if prepared.Severity == "" || prepared.Action == "" {
		if eval, ok := domain.SelectPrimaryEvaluation(prepared.Evaluations, e.severityPriority); ok {
			if prepared.Severity == "" {
				prepared.Severity = eval.Severity
			}
			if prepared.Action == "" {
				prepared.Action = eval.Action
			}
		}
	}
	if prepared.SourceFactDigest == "" {
		prepared.SourceFactDigest = prepared.ComputeSourceFactDigest()
	}

	created, err := e.store.CreateEvent(ctx, prepared)
	if err != nil {
		return store.StoredEvent{}, fmt.Errorf("create event %q: %w", prepared.EventID, err)
	}
	return created.StoredEvent, nil
}

func (e *Engine) resolvePrimaryEvaluation(event domain.Event) (severity string, action domain.EventAction, reason string) {
	if eval, ok := domain.SelectPrimaryEvaluation(event.Evaluations, e.severityPriority); ok {
		sev := eval.Severity
		if sev == "" {
			sev = event.Severity
		}
		act := eval.Action
		if act == "" {
			act = event.Action
		}
		return sev, act, eval.ActionReason
	}
	act := event.Action
	if act == "" {
		act = domain.EventActionTriggered
	}
	return event.Severity, act, ""
}

func (e *Engine) isSeverityUpgrade(currentSev, incomingSev string) bool {
	if incomingSev == "" || incomingSev == currentSev {
		return false
	}
	curRank := e.severityRank(currentSev)
	newRank := e.severityRank(incomingSev)
	return newRank < curRank
}

func (e *Engine) severityRank(sev string) int {
	if p, ok := e.severityPriority[sev]; ok {
		return p
	}
	if p, ok := e.severityPriority[strings.ToLower(strings.TrimSpace(sev))]; ok {
		return p
	}
	return math.MaxInt
}

func buildNewAlertFromEvent(event domain.Event, severity string, now time.Time) (domain.Alert, error) {
	createAt := event.CreateAt
	if createAt.IsZero() {
		createAt = now
	}
	alertID, err := domain.GenerateAlertID(event, createAt)
	if err != nil {
		return domain.Alert{}, fmt.Errorf("generate alert id: %w", err)
	}
	beginAt := event.OccurredAt
	if beginAt.IsZero() {
		beginAt = now
	}
	ingestedAt := now.Round(0).UTC()
	trace := event.EnrichTrace.Clone()
	if trace == nil {
		trace = &domain.EnrichTrace{PrimarySeverity: severity}
	}
	enrichStatus := event.EnrichStatus
	if enrichStatus == "" {
		enrichStatus = domain.EnrichStatusSkipped
	}

	return domain.Alert{
		Revision:           1,
		EventSourceVersion: event.EventSourceVersion,
		AlertID:            alertID,
		BKTenantID:         event.BKTenantID,
		BKBizID:            event.BKBizID,
		EventSourceID:      event.EventSourceID,
		SourceName:         event.SourceName,
		Fingerprint:        event.Fingerprint,
		Title:              event.Title,
		Content:            event.Content,
		Object:             event.Object,
		Severity:           severity,
		Dimensions:         event.Dimensions.Clone(),
		DimensionInfo:      event.DimensionInfo,
		SubjectSystem:      event.SubjectSystem,
		SubjectType:        event.SubjectType,
		SubjectID:          event.SubjectID,
		SubjectName:        event.SubjectName,
		ModelID:            event.ModelID,
		ModelInstID:        event.ModelInstID,
		ModelName:          event.ModelName,
		StrategyID:         event.StrategyID,
		StrategyName:       event.StrategyName,
		ItemID:             event.ItemID,
		Item:               event.Item,
		MetricID:           event.MetricID,
		SourceEventID:      event.SourceEventID,
		SourceAlertID:      event.SourceAlertID,
		Labels:             event.Labels.Clone(),
		ExtraData:          event.ExtraData.Clone(),
		Status:             domain.AlertStatusActive,
		ResponseState:      domain.AlertResponseStateActive,
		LatestEventID:      event.EventID,
		LastOccurredAt:     beginAt,
		IngestedAt:         ingestedAt,
		UpdateAt:           ingestedAt,
		TriggerEventID:     event.EventID,
		BeginAt:            beginAt,
		CreateAt:           createAt,
		EnrichStatus:       enrichStatus,
		EnrichSeverity:     severity,
		RawOverrides:       domain.CloneRawOverrides(event.RawOverrides),
		EnrichTrace:        trace,
	}, nil
}

func buildCloseEndMetadata(cmd handle.CloseAlertCommand) (domain.AlertEndType, *domain.AlertEndOperation) {
	opKind := domain.OperatorKindSystem
	endType := domain.AlertEndTypeSystem
	if strings.EqualFold(strings.TrimSpace(cmd.OperatorKind), "user") {
		opKind = domain.OperatorKindUser
		endType = domain.AlertEndTypeUser
	}

	source := "system"
	switch strings.TrimSpace(cmd.CloseSource) {
	case "auto_close":
		source = "auto_policy"
		opKind = domain.OperatorKindSystem
		endType = domain.AlertEndTypeSystem
	case "manual_close":
		source = "manual"
		opKind = domain.OperatorKindUser
		endType = domain.AlertEndTypeUser
	case "ticket_close":
		source = "work_order"
	case "heal_close":
		source = "self_heal"
		opKind = domain.OperatorKindSystem
		endType = domain.AlertEndTypeSystem
	}

	opID := strings.TrimSpace(cmd.OperationID)
	if opID == "" {
		return endType, nil
	}
	if len(opID) > 128 {
		sum := sha256.Sum256([]byte(opID))
		opID = "op-" + hex.EncodeToString(sum[:16])
	}
	operatorID := strings.TrimSpace(cmd.Operator)
	if operatorID == "" {
		if opKind == domain.OperatorKindUser {
			operatorID = "unknown-user"
		} else {
			operatorID = "linkd-handle"
		}
	}
	return endType, &domain.AlertEndOperation{
		ID:           opID,
		Source:       source,
		OperatorKind: opKind,
		OperatorID:   truncateBytes(operatorID, 256),
	}
}

func buildActionID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return "act-" + hex.EncodeToString(h.Sum(nil)[:16])
}

func nextAlertTimestamp(currentUpdateAt, now time.Time) time.Time {
	candidate := now.Round(0).UTC()
	if !candidate.After(currentUpdateAt) {
		return currentUpdateAt.Add(time.Microsecond)
	}
	return candidate
}

func alertIngestedAt(a domain.Alert) time.Time {
	if !a.IngestedAt.IsZero() {
		return a.IngestedAt
	}
	return a.CreateAt
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func truncateBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}
