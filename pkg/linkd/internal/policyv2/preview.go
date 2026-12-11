// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"linkd/internal/domain"
)

// PreviewMode 标识统一预览接口的三种试算模式。
type PreviewMode string

const (
	PreviewModeRange       PreviewMode = "range"
	PreviewModeSimulate    PreviewMode = "simulate"
	PreviewModeEnrichDebug PreviewMode = "enrich_debug"
)

// HistorySample 表示历史 Event 或 Alert 样本，用于 range / simulate / enrich_debug 试算。
type HistorySample struct {
	ID          string         `json:"id"`
	TenantID    string         `json:"bk_tenant_id"`
	Space       string         `json:"space,omitempty"`
	Source      string         `json:"source,omitempty"`
	Fingerprint string         `json:"fingerprint,omitempty"`
	ModelID     string         `json:"model_id,omitempty"`
	InstanceID  string         `json:"model_inst_id,omitempty"`
	EntityUID   string         `json:"entity_uid,omitempty"`
	Timestamp   time.Time      `json:"timestamp,omitempty"`
	Fields      map[string]any `json:"fields"`
}

// HistoryQuery 描述从历史仓储按租户与范围读取候选样本的查询参数。
type HistoryQuery struct {
	TenantID string
	Kind     Kind
	Space    string
	Source   string
	IDs      []string
	From     *time.Time
	To       *time.Time
	After    string
	Limit    int
}

// HistoryReader 是 range / enrich_debug 预览按需注入的历史事件/告警只读接口。
type HistoryReader interface {
	QueryHistory(ctx context.Context, q HistoryQuery) (samples []HistorySample, next string, err error)
}

// CMDBRelationEdge 描述 CMDB 依赖收敛中一条有向实例关联边。
type CMDBRelationEdge struct {
	PrimaryModel      string `json:"primary_model"`
	PrimaryInstanceID string `json:"primary_inst_id"`
	AsstID            string `json:"asst_id"`
	TargetModel       string `json:"target_model"`
	TargetInstanceID  string `json:"target_inst_id"`
}

// CMDBRelationProvider 抽象 OneModel 有向关联边只读查询，用于 cmdb_dependency 试算。
type CMDBRelationProvider interface {
	HasRelation(ctx context.Context, tenantID string, edge CMDBRelationEdge) (bool, error)
}

// ReleaseRef 引用已发布的不可变 Release 快照进行试算。
type ReleaseRef struct {
	Kind    Kind   `json:"kind"`
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// PreviewDraft 携带未发布草稿 AST 与对应的字段绑定。
type PreviewDraft struct {
	Policy         Policy         `json:"policy"`
	UpdatedAt      time.Time      `json:"updated_at,omitempty"`
	FieldBindings  []FieldBinding `json:"field_bindings,omitempty"`
	BindingsDigest string         `json:"bindings_digest,omitempty"`
}

// PreviewRequest 是 POST /api/v2/policies/preview 的统一请求契约。
type PreviewRequest struct {
	TenantID string      `json:"bk_tenant_id"`
	Mode     PreviewMode `json:"mode"`

	// Draft 与 ReleaseRef 二选一：草稿走只读编译，ReleaseRef 直接读不可变冻结 Release。
	Draft      *PreviewDraft `json:"draft,omitempty"`
	ReleaseRef *ReleaseRef   `json:"release_ref,omitempty"`

	// 范围预览（range）参数：支持显式样本或通过 HistoryReader 按 ID/时间区间拉取。
	SampleIDs      []string        `json:"sample_ids,omitempty"`
	From           *time.Time      `json:"from,omitempty"`
	To             *time.Time      `json:"to,omitempty"`
	After          string          `json:"after,omitempty"`
	Limit          int             `json:"limit,omitempty"`
	Samples        []HistorySample `json:"samples,omitempty"`
	PrimarySamples []HistorySample `json:"primary_samples,omitempty"`

	// 完整试算（simulate）参数。
	EvaluatedAt       *time.Time                  `json:"evaluated_at,omitempty"`
	IncludePublished  bool                        `json:"include_published,omitempty"`
	Events            []HistorySample             `json:"events,omitempty"`
	Alert             *HistorySample              `json:"alert,omitempty"`
	ActivePrimaries   []HistorySample             `json:"active_primaries,omitempty"`
	CalendarSnapshots map[string]CalendarSnapshot `json:"calendar_snapshots,omitempty"`
	CMDBRelations     []CMDBRelationEdge          `json:"cmdb_relations,omitempty"`

	// 丰富草稿调试（enrich_debug）参数。
	Input         *HistorySample `json:"input,omitempty"`
	CMDBInstances []CMDBInstance `json:"cmdb_instances,omitempty"`
}

// RangeMatchItem 记录单条历史样本在 range 模式下的匹配与求值诊断。
type RangeMatchItem struct {
	SampleID  string `json:"sample_id"`
	Role      string `json:"role,omitempty"` // match | primary | child
	RuleID    string `json:"rule_id,omitempty"`
	Matched   bool   `json:"matched"`
	Evaluated bool   `json:"evaluated"`
	TriState  string `json:"tri_state"`
	Reason    string `json:"reason,omitempty"`
}

// RangePreviewResult 汇总 range 模式试算输出，明确标出略过的维度。
type RangePreviewResult struct {
	PolicyID          string           `json:"policy_id"`
	Kind              Kind             `json:"kind"`
	BindingsDigest    string           `json:"bindings_digest"`
	SkippedDimensions []string         `json:"skipped_dimensions"`
	Scanned           int              `json:"scanned"`
	Count             int              `json:"count"`
	UnavailableCount  int              `json:"unavailable_count"`
	Next              string           `json:"next,omitempty"`
	Items             []RangeMatchItem `json:"items"`
}

// SimulateEventOutcome 记录防抖抑制序列模拟中单条事件的判定与窗口计数。
type SimulateEventOutcome struct {
	EventID     string `json:"event_id"`
	PolicyID    string `json:"policy_id,omitempty"`
	RuleID      string `json:"rule_id,omitempty"`
	Decision    string `json:"decision"` // suppressed | allow | unknown
	CreateAlert bool   `json:"create_alert"`
	WindowCount int    `json:"window_count,omitempty"`
	Threshold   int    `json:"threshold,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// CandidateTrace 记录多策略仲裁中每条候选策略的胜出或未胜出原因。
type CandidateTrace struct {
	PolicyID string `json:"policy_id"`
	RuleID   string `json:"rule_id,omitempty"`
	Version  int64  `json:"version,omitempty"`
	Priority int    `json:"priority,omitempty"`
	Action   string `json:"action,omitempty"`
	Matched  bool   `json:"matched"`
	TriState string `json:"tri_state"`
	Won      bool   `json:"won"`
	Reason   string `json:"reason,omitempty"`
}

// SimulatePreviewResult 汇总 simulate 模式的评估时间、决策结果、计划副作用与候选轨迹。
type SimulatePreviewResult struct {
	Kind           Kind                   `json:"kind"`
	EvaluatedAt    time.Time              `json:"evaluated_at"`
	Scope          string                 `json:"scope"`
	Matched        bool                   `json:"matched"`
	Evaluated      bool                   `json:"evaluated"`
	WinningPolicy  string                 `json:"winning_policy_id,omitempty"`
	WinningRule    string                 `json:"winning_rule_id,omitempty"`
	Decision       string                 `json:"decision,omitempty"`
	Action         string                 `json:"action,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	AddTags        []string               `json:"add_tags,omitempty"`
	PrimaryAlertID string                 `json:"primary_alert_id,omitempty"`
	ChildStatus    string                 `json:"child_status,omitempty"`
	PlannedEffect  map[string]any         `json:"planned_effect,omitempty"`
	Events         []SimulateEventOutcome `json:"events,omitempty"`
	Candidates     []CandidateTrace       `json:"candidates,omitempty"`
}

// PreviewResponse 是 POST /api/v2/policies/preview 的统一响应外壳。
type PreviewResponse struct {
	Mode        PreviewMode            `json:"mode"`
	Range       *RangePreviewResult    `json:"range,omitempty"`
	Simulate    *SimulatePreviewResult `json:"simulate,omitempty"`
	EnrichDebug *EnrichResult          `json:"enrich_debug,omitempty"`
}

// PreviewDeps 集中注入预览引擎所需的只读外部端口，全部为可选窄接口。
type PreviewDeps struct {
	Service       *Service
	History       HistoryReader
	Targets       TargetResolver
	Calendars     CalendarProvider
	CMDB          CMDBLookup
	CMDBRelations CMDBRelationProvider
}

// PreviewService 实现三模式只读 Dry-Run 试算，复用生产编译器与求值内核，绝不产生外部写副作用。
type PreviewService struct {
	deps PreviewDeps
	now  func() time.Time
}

// NewPreviewService 构造三模式预览服务。
func NewPreviewService(deps PreviewDeps) *PreviewService {
	return &PreviewService{
		deps: deps,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// Preview 根据 req.Mode 分派到 range / simulate / enrich_debug 执行只读试算。
func (p *PreviewService) Preview(ctx context.Context, req PreviewRequest) (PreviewResponse, error) {
	if err := ctx.Err(); err != nil {
		return PreviewResponse{}, err
	}
	if err := domain.ValidateIdentityPart("bk_tenant_id", req.TenantID, 64); err != nil {
		return PreviewResponse{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if (req.Draft == nil && req.ReleaseRef == nil) || (req.Draft != nil && req.ReleaseRef != nil) {
		return PreviewResponse{}, fmt.Errorf("%w: exactly one of draft or release_ref is required", ErrInvalid)
	}

	compiled, updatedAt, _, err := p.resolveTargetPolicy(ctx, req.TenantID, req.Draft, req.ReleaseRef)
	if err != nil {
		return PreviewResponse{}, err
	}

	switch req.Mode {
	case PreviewModeRange:
		res, err := p.previewRange(ctx, req, compiled)
		if err != nil {
			return PreviewResponse{}, err
		}
		return PreviewResponse{Mode: PreviewModeRange, Range: &res}, nil
	case PreviewModeSimulate:
		res, err := p.previewSimulate(ctx, req, compiled, updatedAt)
		if err != nil {
			return PreviewResponse{}, err
		}
		return PreviewResponse{Mode: PreviewModeSimulate, Simulate: &res}, nil
	case PreviewModeEnrichDebug:
		res, err := p.previewEnrichDebug(ctx, req, compiled)
		if err != nil {
			return PreviewResponse{}, err
		}
		return PreviewResponse{Mode: PreviewModeEnrichDebug, EnrichDebug: &res}, nil
	default:
		return PreviewResponse{}, fmt.Errorf("%w: unsupported preview mode %q", ErrInvalid, req.Mode)
	}
}

func (p *PreviewService) resolveTargetPolicy(ctx context.Context, tenantID string, draft *PreviewDraft, ref *ReleaseRef) (*CompiledPolicy, time.Time, int64, error) {
	if draft != nil {
		compiled, err := Compile(draft.Policy, CompileOptions{
			FieldBindings:         draft.FieldBindings,
			BindingsDigest:        draft.BindingsDigest,
			RequireFieldBindings:  len(draft.FieldBindings) > 0,
			RequireBindingsDigest: draft.BindingsDigest != "",
		})
		if err != nil {
			return nil, time.Time{}, 0, err
		}
		updatedAt := draft.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = p.now().UTC()
		}
		return compiled, updatedAt.UTC(), 0, nil
	}

	if p.deps.Service == nil {
		return nil, time.Time{}, 0, fmt.Errorf("%w: release service unavailable", ErrUnavailable)
	}
	rel, err := p.deps.Service.GetRelease(ctx, Scope{TenantID: tenantID, Kind: ref.Kind}, ref.ID, ref.Version)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	if rel.Deleted || rel.Spec == nil {
		return nil, time.Time{}, 0, fmt.Errorf("%w: release %s/%s@%d is deleted", ErrInvalid, ref.Kind, ref.ID, ref.Version)
	}
	// 已发布版本直接使用其冻结的 field_bindings 与 bindings_digest 编译，不依赖当前目录重新解释。
	compiled, err := Compile(rel.Spec.Policy, CompileOptions{
		FieldBindings:         rel.Spec.FieldBindings,
		BindingsDigest:        rel.Spec.BindingsDigest,
		RequireFieldBindings:  len(rel.Spec.FieldBindings) > 0,
		RequireBindingsDigest: len(rel.Spec.FieldBindings) > 0,
	})
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	return compiled, rel.Spec.UpdatedAt.UTC(), rel.Version, nil
}

// previewRange 按 scope AND target AND alert 筛选历史样本，明确忽略 enabled 与 schedule。
func (p *PreviewService) previewRange(ctx context.Context, req PreviewRequest, compiled *CompiledPolicy) (RangePreviewResult, error) {
	samples := req.Samples
	next := ""
	if len(samples) == 0 && p.deps.History != nil {
		limit := req.Limit
		if limit <= 0 {
			limit = 10
		}
		if limit > MaxPageSize {
			limit = MaxPageSize
		}
		fetched, nextCursor, err := p.deps.History.QueryHistory(ctx, HistoryQuery{
			TenantID: req.TenantID,
			Kind:     compiled.Policy.Kind,
			Space:    compiled.Policy.Scope.Space,
			Source:   compiled.Policy.Scope.Source,
			IDs:      req.SampleIDs,
			From:     req.From,
			To:       req.To,
			After:    req.After,
			Limit:    limit,
		})
		if err != nil {
			return RangePreviewResult{}, fmt.Errorf("%w: query history: %w", ErrUnavailable, err)
		}
		samples = fetched
		next = nextCursor
	}

	res := RangePreviewResult{
		PolicyID:          compiled.Policy.Metadata.ID,
		Kind:              compiled.Policy.Kind,
		BindingsDigest:    compiled.BindingsDigest,
		SkippedDimensions: []string{"enabled", "schedule"},
		Next:              next,
		Items:             make([]RangeMatchItem, 0, len(samples)),
	}

	for _, sample := range samples {
		res.Scanned++
		if sample.TenantID != "" && sample.TenantID != req.TenantID {
			res.UnavailableCount++
			res.Items = append(res.Items, RangeMatchItem{
				SampleID:  sample.ID,
				Matched:   false,
				Evaluated: false,
				TriState:  TriUnknown.String(),
				Reason:    "cross-tenant sample rejected",
			})
			continue
		}
		if !matchSampleScope(compiled.Policy, sample) {
			res.Items = append(res.Items, RangeMatchItem{
				SampleID:  sample.ID,
				Matched:   false,
				Evaluated: true,
				TriState:  TriFalse.String(),
				Reason:    "outside policy scope",
			})
			continue
		}

		item := p.evaluateRangeSample(ctx, req.TenantID, compiled, sample, req.PrimarySamples)
		if !item.Evaluated {
			res.UnavailableCount++
		}
		if item.Matched {
			res.Count++
		}
		res.Items = append(res.Items, item)
	}
	return res, nil
}

func (p *PreviewService) evaluateRangeSample(ctx context.Context, tenantID string, compiled *CompiledPolicy, sample HistorySample, primaries []HistorySample) RangeMatchItem {
	view := NewMapFieldView(sample.Fields, compiled.FieldBindings)
	tInput := TargetMatchInput{
		TenantID:   tenantID,
		Space:      sample.Space,
		ModelID:    sample.ModelID,
		InstanceID: sample.InstanceID,
		EntityUID:  sample.EntityUID,
	}

	bestUnknownReason := ""
	for _, rule := range compiled.Rules {
		// 1. 公共 target + alert 谓词（范围预览不评估 schedule）。
		targetState, targetReason := EvaluateTarget(ctx, tInput, rule.Target, p.deps.Targets)
		if targetState == TriFalse {
			continue
		}
		alertState, alertReason := rule.Alert.Evaluate(ctx, EvaluateContext{View: view})
		baseState := targetState.And(alertState)
		if baseState == TriFalse {
			continue
		}
		if baseState == TriUnknown {
			if bestUnknownReason == "" {
				if targetState == TriUnknown {
					bestUnknownReason = targetReason
				} else {
					bestUnknownReason = alertReason
				}
			}
			continue
		}

		// 2. 依赖收敛方案按 primary / child 角色分别说明范围命中。
		if compiled.Policy.Kind == KindConvergence && rule.Convergence != nil {
			switch rule.Convergence.Type {
			case SchemeCustomDependency:
				pState, pReason := rule.Convergence.PrimaryAlert.Evaluate(ctx, EvaluateContext{View: view})
				if pState == TriTrue {
					return RangeMatchItem{SampleID: sample.ID, Role: "primary", RuleID: rule.Raw.ID, Matched: true, Evaluated: true, TriState: TriTrue.String()}
				}
				if pState == TriUnknown && bestUnknownReason == "" {
					bestUnknownReason = pReason
				}
				for _, ps := range primaries {
					if ps.TenantID != "" && ps.TenantID != tenantID {
						continue
					}
					pView := NewMapFieldView(ps.Fields, compiled.FieldBindings)
					cState, cReason := rule.Convergence.ChildAlert.Evaluate(ctx, EvaluateContext{View: view, Primary: pView})
					if cState == TriTrue {
						return RangeMatchItem{SampleID: sample.ID, Role: "child", RuleID: rule.Raw.ID, Matched: true, Evaluated: true, TriState: TriTrue.String()}
					}
					if cState == TriUnknown && bestUnknownReason == "" {
						bestUnknownReason = cReason
					}
				}
				continue
			case SchemeCMDBDependency:
				if sample.ModelID == rule.Convergence.PrimaryModel {
					pState, pReason := rule.Convergence.PrimaryAlert.Evaluate(ctx, EvaluateContext{View: view})
					if pState == TriTrue {
						return RangeMatchItem{SampleID: sample.ID, Role: "primary", RuleID: rule.Raw.ID, Matched: true, Evaluated: true, TriState: TriTrue.String()}
					}
					if pState == TriUnknown && bestUnknownReason == "" {
						bestUnknownReason = pReason
					}
				}
				for _, tgt := range rule.Convergence.Targets {
					if sample.ModelID != tgt.Model {
						continue
					}
					cState, cReason := tgt.Alert.Evaluate(ctx, EvaluateContext{View: view})
					if cState == TriTrue {
						return RangeMatchItem{SampleID: sample.ID, Role: "child", RuleID: rule.Raw.ID, Matched: true, Evaluated: true, TriState: TriTrue.String()}
					}
					if cState == TriUnknown && bestUnknownReason == "" {
						bestUnknownReason = cReason
					}
				}
				continue
			}
		}

		return RangeMatchItem{
			SampleID:  sample.ID,
			Role:      "match",
			RuleID:    rule.Raw.ID,
			Matched:   true,
			Evaluated: true,
			TriState:  TriTrue.String(),
		}
	}

	if bestUnknownReason != "" {
		return RangeMatchItem{
			SampleID:  sample.ID,
			Matched:   false,
			Evaluated: false,
			TriState:  TriUnknown.String(),
			Reason:    bestUnknownReason,
		}
	}
	return RangeMatchItem{
		SampleID:  sample.ID,
		Matched:   false,
		Evaluated: true,
		TriState:  TriFalse.String(),
	}
}

type simCandidate struct {
	compiled  *CompiledPolicy
	updatedAt time.Time
	version   int64
}

// previewSimulate 执行带虚拟时钟、启停、时间窗/日历、窗口计数与多策略仲裁的完整状态试算。
func (p *PreviewService) previewSimulate(ctx context.Context, req PreviewRequest, primary *CompiledPolicy, primaryUpdatedAt time.Time) (SimulatePreviewResult, error) {
	evaluatedAt := p.now().UTC()
	if req.EvaluatedAt != nil && !req.EvaluatedAt.IsZero() {
		evaluatedAt = req.EvaluatedAt.UTC()
	} else if req.Alert != nil && !req.Alert.Timestamp.IsZero() {
		evaluatedAt = req.Alert.Timestamp.UTC()
	}

	calProvider := p.effectiveCalendarProvider(req.CalendarSnapshots)
	candidates, err := p.loadSimulationCandidates(ctx, req, primary, primaryUpdatedAt)
	if err != nil {
		return SimulatePreviewResult{}, err
	}

	switch primary.Policy.Kind {
	case KindSuppression:
		return p.simulateSuppression(ctx, req, candidates, evaluatedAt, calProvider), nil
	case KindShield:
		return p.simulateShield(ctx, req, candidates, evaluatedAt, calProvider), nil
	case KindConvergence:
		return p.simulateConvergence(ctx, req, candidates, evaluatedAt, calProvider), nil
	case KindHandle:
		return p.simulateHandle(ctx, req, candidates, evaluatedAt, calProvider), nil
	default:
		return SimulatePreviewResult{}, fmt.Errorf("%w: simulate mode does not apply to %s; use enrich_debug", ErrInvalid, primary.Policy.Kind)
	}
}

func (p *PreviewService) effectiveCalendarProvider(inline map[string]CalendarSnapshot) CalendarProvider {
	if len(inline) > 0 {
		return &StaticCalendarProvider{Snapshots: inline}
	}
	return p.deps.Calendars
}

func (p *PreviewService) loadSimulationCandidates(ctx context.Context, req PreviewRequest, primary *CompiledPolicy, primaryUpdatedAt time.Time) ([]simCandidate, error) {
	byID := map[string]simCandidate{
		primary.Policy.Metadata.ID: {
			compiled:  primary,
			updatedAt: primaryUpdatedAt,
		},
	}
	if req.IncludePublished && p.deps.Service != nil {
		cat, err := p.deps.Service.ListActiveReleases(ctx, req.TenantID, primary.Policy.Kind)
		if err != nil {
			return nil, err
		}
		for _, rel := range cat.Releases {
			if _, replaced := byID[rel.ID]; replaced || rel.Spec == nil {
				continue
			}
			c, err := Compile(rel.Spec.Policy, CompileOptions{
				FieldBindings:  rel.Spec.FieldBindings,
				BindingsDigest: rel.Spec.BindingsDigest,
			})
			if err != nil {
				continue
			}
			byID[rel.ID] = simCandidate{
				compiled:  c,
				updatedAt: rel.Spec.UpdatedAt.UTC(),
				version:   rel.Version,
			}
		}
	}
	out := make([]simCandidate, 0, len(byID))
	for _, c := range byID {
		out = append(out, c)
	}
	return out, nil
}

func (p *PreviewService) simulateSuppression(ctx context.Context, req PreviewRequest, candidates []simCandidate, defaultAt time.Time, cal CalendarProvider) SimulatePreviewResult {
	// 抑制策略按 updated_at DESC, id ASC 排序，命中首条后独占结束。
	slices.SortFunc(candidates, func(a, b simCandidate) int {
		if !a.updatedAt.Equal(b.updatedAt) {
			if a.updatedAt.After(b.updatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.compiled.Policy.Metadata.ID, b.compiled.Policy.Metadata.ID)
	})

	events := req.Events
	if len(events) == 0 && req.Alert != nil {
		events = []HistorySample{*req.Alert}
	}

	// 按 (policyID, ruleID, source, fingerprint) 维护请求内滑动窗口时间戳，绝不触碰线上状态。
	windows := make(map[string][]time.Time)
	outcomes := make([]SimulateEventOutcome, 0, len(events))

	for _, ev := range events {
		at := defaultAt
		if !ev.Timestamp.IsZero() {
			at = ev.Timestamp.UTC()
		}
		if ev.TenantID != "" && ev.TenantID != req.TenantID {
			outcomes = append(outcomes, SimulateEventOutcome{EventID: ev.ID, Decision: "unknown", CreateAlert: false, Reason: "cross-tenant event rejected"})
			continue
		}

		matched := false
		for _, cand := range candidates {
			if !cand.compiled.Policy.Metadata.IsEnabled() || !matchSampleScope(cand.compiled.Policy, ev) {
				continue
			}
			rule, state, reason := p.matchFirstRule(ctx, req.TenantID, cand.compiled, ev, at, cal)
			if state == TriUnknown {
				outcomes = append(outcomes, SimulateEventOutcome{
					EventID:     ev.ID,
					PolicyID:    cand.compiled.Policy.Metadata.ID,
					Decision:    "unknown",
					CreateAlert: false,
					Reason:      reason,
				})
				matched = true
				break
			}
			if state != TriTrue || rule == nil || rule.Suppression == nil {
				continue
			}

			key := fmt.Sprintf("%s|%s|%s|%s", cand.compiled.Policy.Metadata.ID, rule.Raw.ID, ev.Source, ev.Fingerprint)
			cutoff := at.Add(-rule.Suppression.Window)
			kept := make([]time.Time, 0, len(windows[key])+1)
			for _, ts := range windows[key] {
				if !ts.Before(cutoff) && !ts.After(at) {
					kept = append(kept, ts)
				}
			}
			kept = append(kept, at)
			windows[key] = kept

			if len(kept) >= rule.Suppression.Threshold {
				outcomes = append(outcomes, SimulateEventOutcome{
					EventID:     ev.ID,
					PolicyID:    cand.compiled.Policy.Metadata.ID,
					RuleID:      rule.Raw.ID,
					Decision:    "allow",
					CreateAlert: true,
					WindowCount: len(kept),
					Threshold:   rule.Suppression.Threshold,
				})
			} else {
				outcomes = append(outcomes, SimulateEventOutcome{
					EventID:     ev.ID,
					PolicyID:    cand.compiled.Policy.Metadata.ID,
					RuleID:      rule.Raw.ID,
					Decision:    "suppressed",
					CreateAlert: false,
					WindowCount: len(kept),
					Threshold:   rule.Suppression.Threshold,
				})
			}
			matched = true
			break
		}
		if !matched {
			outcomes = append(outcomes, SimulateEventOutcome{
				EventID:     ev.ID,
				Decision:    "allow",
				CreateAlert: true,
				Reason:      "no suppression policy matched",
			})
		}
	}

	res := SimulatePreviewResult{
		Kind:        KindSuppression,
		EvaluatedAt: defaultAt,
		Scope:       "in_memory_sequence",
		Evaluated:   true,
		Events:      outcomes,
	}
	if len(outcomes) > 0 {
		last := outcomes[len(outcomes)-1]
		res.Matched = last.PolicyID != ""
		res.WinningPolicy = last.PolicyID
		res.WinningRule = last.RuleID
		res.Decision = last.Decision
		res.Reason = last.Reason
	}
	return res
}

func (p *PreviewService) simulateShield(ctx context.Context, req PreviewRequest, candidates []simCandidate, at time.Time, cal CalendarProvider) SimulatePreviewResult {
	slices.SortFunc(candidates, func(a, b simCandidate) int {
		if !a.updatedAt.Equal(b.updatedAt) {
			if a.updatedAt.After(b.updatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.compiled.Policy.Metadata.ID, b.compiled.Policy.Metadata.ID)
	})

	res := SimulatePreviewResult{
		Kind:        KindShield,
		EvaluatedAt: at,
		Scope:       "single_alert_dry_run",
		Evaluated:   true,
		Candidates:  make([]CandidateTrace, 0, len(candidates)),
	}
	if req.Alert == nil {
		res.Evaluated = false
		res.Reason = "alert input is required for shield simulation"
		return res
	}
	alert := *req.Alert
	if alert.TenantID != "" && alert.TenantID != req.TenantID {
		res.Evaluated = false
		res.Reason = "cross-tenant alert rejected"
		return res
	}

	won := false
	for _, cand := range candidates {
		tr := CandidateTrace{
			PolicyID: cand.compiled.Policy.Metadata.ID,
			Version:  cand.version,
		}
		if !cand.compiled.Policy.Metadata.IsEnabled() {
			tr.TriState = TriFalse.String()
			tr.Reason = "policy disabled"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		if !matchSampleScope(cand.compiled.Policy, alert) {
			tr.TriState = TriFalse.String()
			tr.Reason = "outside policy scope"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		rule, state, reason := p.matchFirstRule(ctx, req.TenantID, cand.compiled, alert, at, cal)
		tr.TriState = state.String()
		tr.Reason = reason
		if state == TriUnknown {
			res.Evaluated = false
		}
		if state == TriTrue && rule != nil && rule.Shield != nil {
			tr.RuleID = rule.Raw.ID
			tr.Matched = true
			if !won {
				won = true
				tr.Won = true
				res.Matched = true
				res.WinningPolicy = cand.compiled.Policy.Metadata.ID
				res.WinningRule = rule.Raw.ID
				res.Decision = "shield"
				res.Reason = rule.Shield.Reason
				res.AddTags = slices.Clone(rule.Shield.AddTags)
			} else {
				tr.Reason = "shadowed by newer shield policy"
			}
		}
		res.Candidates = append(res.Candidates, tr)
	}
	return res
}

func (p *PreviewService) simulateConvergence(ctx context.Context, req PreviewRequest, candidates []simCandidate, at time.Time, cal CalendarProvider) SimulatePreviewResult {
	// 收敛策略仲裁序：updated_at DESC -> scheme 序(custom_dependency -> cmdb_dependency -> aggregate) -> id ASC。
	schemeOrder := func(c *CompiledPolicy) int {
		switch ConvergenceSchemeType(c.Summary.SchemeType) {
		case SchemeCustomDependency:
			return 1
		case SchemeCMDBDependency:
			return 2
		case SchemeAggregate:
			return 3
		default:
			return 9
		}
	}
	slices.SortFunc(candidates, func(a, b simCandidate) int {
		if !a.updatedAt.Equal(b.updatedAt) {
			if a.updatedAt.After(b.updatedAt) {
				return -1
			}
			return 1
		}
		if oa, ob := schemeOrder(a.compiled), schemeOrder(b.compiled); oa != ob {
			return oa - ob
		}
		return strings.Compare(a.compiled.Policy.Metadata.ID, b.compiled.Policy.Metadata.ID)
	})

	res := SimulatePreviewResult{
		Kind:        KindConvergence,
		EvaluatedAt: at,
		Scope:       "in_memory_convergence",
		Evaluated:   true,
		Candidates:  make([]CandidateTrace, 0, len(candidates)),
	}
	if req.Alert == nil {
		res.Evaluated = false
		res.Reason = "incoming alert is required for convergence simulation"
		return res
	}
	incoming := *req.Alert
	if incoming.TenantID != "" && incoming.TenantID != req.TenantID {
		res.Evaluated = false
		res.Reason = "cross-tenant alert rejected"
		return res
	}

	for _, cand := range candidates {
		tr := CandidateTrace{
			PolicyID: cand.compiled.Policy.Metadata.ID,
			Version:  cand.version,
		}
		if !cand.compiled.Policy.Metadata.IsEnabled() {
			tr.TriState = TriFalse.String()
			tr.Reason = "policy disabled"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		if !matchSampleScope(cand.compiled.Policy, incoming) {
			tr.TriState = TriFalse.String()
			tr.Reason = "outside policy scope"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		primaryID, ruleID, state, reason := p.matchConvergenceCandidate(ctx, req, cand.compiled, incoming, at, cal)
		tr.RuleID = ruleID
		tr.TriState = state.String()
		tr.Reason = reason
		if state == TriUnknown {
			res.Evaluated = false
		}
		if state == TriTrue && primaryID != "" {
			tr.Matched = true
			if !res.Matched {
				tr.Won = true
				res.Matched = true
				res.WinningPolicy = cand.compiled.Policy.Metadata.ID
				res.WinningRule = ruleID
				res.Decision = "converge"
				res.PrimaryAlertID = primaryID
				res.ChildStatus = "converging"
			} else {
				tr.Reason = "already converged by earlier policy"
			}
		}
		res.Candidates = append(res.Candidates, tr)
	}
	return res
}

func (p *PreviewService) matchConvergenceCandidate(
	ctx context.Context,
	req PreviewRequest,
	compiled *CompiledPolicy,
	incoming HistorySample,
	at time.Time,
	cal CalendarProvider,
) (primaryID string, ruleID string, state TriState, reason string) {
	inView := NewMapFieldView(incoming.Fields, compiled.FieldBindings)
	inTarget := TargetMatchInput{
		TenantID:   req.TenantID,
		Space:      incoming.Space,
		ModelID:    incoming.ModelID,
		InstanceID: incoming.InstanceID,
		EntityUID:  incoming.EntityUID,
	}

	for _, rule := range compiled.Rules {
		if rule.Convergence == nil {
			continue
		}
		schedState, schedReason := EvaluateSchedule(ctx, req.TenantID, rule.Schedule, at, cal)
		if schedState == TriFalse {
			continue
		}
		if schedState == TriUnknown {
			return "", rule.Raw.ID, TriUnknown, schedReason
		}

		tState, tReason := EvaluateTarget(ctx, inTarget, rule.Target, p.deps.Targets)
		aState, aReason := rule.Alert.Evaluate(ctx, EvaluateContext{View: inView})
		base := tState.And(aState)
		if base == TriFalse {
			continue
		}
		if base == TriUnknown {
			if tState == TriUnknown {
				return "", rule.Raw.ID, TriUnknown, tReason
			}
			return "", rule.Raw.ID, TriUnknown, aReason
		}

		for _, prim := range req.ActivePrimaries {
			if prim.ID == incoming.ID {
				continue
			}
			if prim.TenantID != "" && prim.TenantID != req.TenantID {
				continue
			}
			if !matchSampleScope(compiled.Policy, prim) {
				continue
			}
			if !withinConvergenceWindow(prim.Timestamp, at, rule.Convergence.Window) {
				continue
			}
			pView := NewMapFieldView(prim.Fields, compiled.FieldBindings)

			switch rule.Convergence.Type {
			case SchemeCustomDependency:
				ps, _ := rule.Convergence.PrimaryAlert.Evaluate(ctx, EvaluateContext{View: pView})
				if ps != TriTrue {
					continue
				}
				cs, _ := rule.Convergence.ChildAlert.Evaluate(ctx, EvaluateContext{View: inView, Primary: pView})
				if cs == TriTrue {
					return prim.ID, rule.Raw.ID, TriTrue, ""
				}
			case SchemeCMDBDependency:
				if prim.ModelID != rule.Convergence.PrimaryModel {
					continue
				}
				ps, _ := rule.Convergence.PrimaryAlert.Evaluate(ctx, EvaluateContext{View: pView})
				if ps != TriTrue {
					continue
				}
				for _, tgt := range rule.Convergence.Targets {
					if incoming.ModelID != tgt.Model {
						continue
					}
					cs, _ := tgt.Alert.Evaluate(ctx, EvaluateContext{View: inView})
					if cs != TriTrue {
						continue
					}
					edge := CMDBRelationEdge{
						PrimaryModel:      prim.ModelID,
						PrimaryInstanceID: prim.InstanceID,
						AsstID:            tgt.AsstID,
						TargetModel:       incoming.ModelID,
						TargetInstanceID:  incoming.InstanceID,
					}
					linked, lerr := p.hasCMDBRelation(ctx, req.TenantID, edge, req.CMDBRelations)
					if lerr != nil {
						return "", rule.Raw.ID, TriUnknown, lerr.Error()
					}
					if linked {
						return prim.ID, rule.Raw.ID, TriTrue, ""
					}
				}
			case SchemeAggregate:
				if matchAggregateGroup(rule.Convergence.GroupBy, pView, inView) {
					return prim.ID, rule.Raw.ID, TriTrue, ""
				}
			}
		}
	}
	return "", "", TriFalse, "no active primary alert matched within window"
}

func (p *PreviewService) hasCMDBRelation(ctx context.Context, tenantID string, edge CMDBRelationEdge, inline []CMDBRelationEdge) (bool, error) {
	for _, e := range inline {
		if e == edge {
			return true, nil
		}
	}
	if p.deps.CMDBRelations != nil {
		return p.deps.CMDBRelations.HasRelation(ctx, tenantID, edge)
	}
	return false, nil
}

func withinConvergenceWindow(primaryTime, childTime time.Time, window time.Duration) bool {
	if primaryTime.IsZero() || childTime.IsZero() {
		return true
	}
	diff := childTime.Sub(primaryTime)
	if diff < 0 {
		return false
	}
	return diff <= window
}

// matchAggregateGroup 严格校验所有 groupBy 字段在主子告警上均有效且值完全相等。
// 缺失、null、空白字符串、空数组 []、空对象 {} 均视为无效分组，跳过聚合绝不兜底聚在一起。
func matchAggregateGroup(groupBy []string, a, b *FieldView) bool {
	if len(groupBy) == 0 {
		return false
	}
	for _, f := range groupBy {
		va, okA, errA := a.Get(f)
		vb, okB, errB := b.Get(f)
		if errA != nil || errB != nil || !okA || !okB {
			return false
		}
		if !isValidAggregateGroupValue(va) || !isValidAggregateGroupValue(vb) {
			return false
		}
		if !strictValuesEqual(va, vb) {
			return false
		}
	}
	return true
}

func isValidAggregateGroupValue(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func (p *PreviewService) simulateHandle(ctx context.Context, req PreviewRequest, candidates []simCandidate, at time.Time, cal CalendarProvider) SimulatePreviewResult {
	// 告警处理仲裁序：priority ASC -> action 优先级(auto_close>auto_heal>create_ticket>dispatch) -> updated_at DESC -> id ASC。
	slices.SortFunc(candidates, func(a, b simCandidate) int {
		if a.compiled.Summary.Priority != b.compiled.Summary.Priority {
			return a.compiled.Summary.Priority - b.compiled.Summary.Priority
		}
		pa := HandleAction(a.compiled.Summary.Action).Precedence()
		pb := HandleAction(b.compiled.Summary.Action).Precedence()
		if pa != pb {
			return pa - pb
		}
		if !a.updatedAt.Equal(b.updatedAt) {
			if a.updatedAt.After(b.updatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.compiled.Policy.Metadata.ID, b.compiled.Policy.Metadata.ID)
	})

	res := SimulatePreviewResult{
		Kind:        KindHandle,
		EvaluatedAt: at,
		Scope:       "handle_arbitration_dry_run",
		Evaluated:   true,
		Candidates:  make([]CandidateTrace, 0, len(candidates)),
	}
	if req.Alert == nil {
		res.Evaluated = false
		res.Reason = "alert input is required for handle simulation"
		return res
	}
	alert := *req.Alert
	if alert.TenantID != "" && alert.TenantID != req.TenantID {
		res.Evaluated = false
		res.Reason = "cross-tenant alert rejected"
		return res
	}

	won := false
	for _, cand := range candidates {
		tr := CandidateTrace{
			PolicyID: cand.compiled.Policy.Metadata.ID,
			Version:  cand.version,
			Priority: cand.compiled.Summary.Priority,
			Action:   cand.compiled.Summary.Action,
		}
		if !cand.compiled.Policy.Metadata.IsEnabled() {
			tr.TriState = TriFalse.String()
			tr.Reason = "policy disabled"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		if !matchSampleScope(cand.compiled.Policy, alert) {
			tr.TriState = TriFalse.String()
			tr.Reason = "outside policy scope"
			res.Candidates = append(res.Candidates, tr)
			continue
		}
		rule, state, reason := p.matchFirstRule(ctx, req.TenantID, cand.compiled, alert, at, cal)
		tr.TriState = state.String()
		tr.Reason = reason
		if state == TriUnknown {
			res.Evaluated = false
		}
		if state == TriTrue && rule != nil && rule.Handle != nil {
			tr.RuleID = rule.Raw.ID
			tr.Action = string(rule.Handle.Raw.Action)
			tr.Matched = true
			if !won {
				won = true
				tr.Won = true
				res.Matched = true
				res.WinningPolicy = cand.compiled.Policy.Metadata.ID
				res.WinningRule = rule.Raw.ID
				res.Decision = string(rule.Handle.Raw.Action)
				res.Action = string(rule.Handle.Raw.Action)
				res.PlannedEffect = buildHandlePlannedEffect(rule.Handle, NewMapFieldView(alert.Fields, cand.compiled.FieldBindings))
			} else {
				tr.Reason = "lost arbitration to higher-priority handle policy"
			}
		}
		res.Candidates = append(res.Candidates, tr)
	}
	return res
}

func buildHandlePlannedEffect(h *CompiledHandleThen, view *FieldView) map[string]any {
	effect := map[string]any{
		"action": h.Raw.Action,
	}
	if h.Raw.Reason != "" {
		effect["reason"] = h.Raw.Reason
	}
	if h.Raw.Assignees != nil {
		effect["assignees"] = h.Raw.Assignees
	}
	if h.RemarkTmpl != nil {
		if rendered, err := h.RemarkTmpl.Render(view.Lookup); err == nil {
			effect["remark"] = rendered
		} else {
			effect["remark"] = h.Raw.Remark
			effect["remark_render_warning"] = err.Error()
		}
	}
	if h.Raw.TicketSystemID != "" {
		effect["ticketSystemId"] = h.Raw.TicketSystemID
		effect["ticketFlowId"] = h.Raw.TicketFlowID
	}
	if h.Raw.HealFlowID != "" {
		effect["healFlowId"] = h.Raw.HealFlowID
		if h.Raw.NeedApproval != nil {
			effect["needApproval"] = *h.Raw.NeedApproval
		}
	}
	if len(h.Raw.Params) > 0 {
		renderedParams := make(map[string]any, len(h.Raw.Params))
		for k, v := range h.Raw.Params {
			if tmpl, ok := h.ParamTmpls[k]; ok {
				if out, err := tmpl.Render(view.Lookup); err == nil {
					renderedParams[k] = out
					continue
				}
			}
			renderedParams[k] = v
		}
		effect["params"] = renderedParams
	}
	return effect
}

func (p *PreviewService) matchFirstRule(
	ctx context.Context,
	tenantID string,
	compiled *CompiledPolicy,
	sample HistorySample,
	at time.Time,
	cal CalendarProvider,
) (*CompiledRule, TriState, string) {
	view := NewMapFieldView(sample.Fields, compiled.FieldBindings)
	tInput := TargetMatchInput{
		TenantID:   tenantID,
		Space:      sample.Space,
		ModelID:    sample.ModelID,
		InstanceID: sample.InstanceID,
		EntityUID:  sample.EntityUID,
	}

	unknownReason := ""
	for i := range compiled.Rules {
		rule := &compiled.Rules[i]
		if !rule.Raw.IsEnabled() {
			continue
		}
		sState, sReason := EvaluateSchedule(ctx, tenantID, rule.Schedule, at, cal)
		if sState == TriFalse {
			continue
		}
		tState, tReason := EvaluateTarget(ctx, tInput, rule.Target, p.deps.Targets)
		if tState == TriFalse {
			continue
		}
		aState, aReason := rule.Alert.Evaluate(ctx, EvaluateContext{View: view})
		combined := sState.And(tState).And(aState)
		if combined == TriTrue {
			return rule, TriTrue, ""
		}
		if combined == TriUnknown && unknownReason == "" {
			switch {
			case sState == TriUnknown:
				unknownReason = sReason
			case tState == TriUnknown:
				unknownReason = tReason
			default:
				unknownReason = aReason
			}
		}
	}
	if unknownReason != "" {
		return nil, TriUnknown, unknownReason
	}
	return nil, TriFalse, "no rule matched"
}

func (p *PreviewService) previewEnrichDebug(ctx context.Context, req PreviewRequest, compiled *CompiledPolicy) (EnrichResult, error) {
	if compiled.Policy.Kind != KindEnrich {
		return EnrichResult{}, fmt.Errorf("%w: enrich_debug requires AlertEnrichPolicy, got %s", ErrInvalid, compiled.Policy.Kind)
	}
	sample := req.Input
	if sample == nil && len(req.Samples) > 0 {
		sample = &req.Samples[0]
	}
	if sample == nil && len(req.SampleIDs) > 0 && p.deps.History != nil {
		fetched, _, err := p.deps.History.QueryHistory(ctx, HistoryQuery{
			TenantID: req.TenantID,
			Kind:     KindEnrich,
			Source:   compiled.Policy.Scope.Source,
			IDs:      req.SampleIDs[:1],
			Limit:    1,
		})
		if err != nil {
			return EnrichResult{}, fmt.Errorf("%w: load enrich sample: %w", ErrUnavailable, err)
		}
		if len(fetched) > 0 {
			sample = &fetched[0]
		}
	}
	if sample == nil {
		return EnrichResult{}, fmt.Errorf("%w: enrich_debug requires input sample", ErrInvalid)
	}
	if sample.TenantID != "" && sample.TenantID != req.TenantID {
		return EnrichResult{}, fmt.Errorf("%w: cross-tenant enrich sample rejected", ErrAccess)
	}
	if sample.Source != "" && sample.Source != compiled.Policy.Scope.Source {
		return EnrichResult{}, fmt.Errorf("%w: sample source %q does not match policy scope.source %q", ErrInvalid, sample.Source, compiled.Policy.Scope.Source)
	}

	view := NewMapFieldView(sample.Fields, compiled.FieldBindings)
	cmdb := p.deps.CMDB
	if len(req.CMDBInstances) > 0 {
		cmdb = &StaticCMDBLookup{Instances: req.CMDBInstances}
	}
	return ExecuteEnrich(ctx, req.TenantID, compiled, view, cmdb)
}

func matchSampleScope(policy Policy, sample HistorySample) bool {
	if policy.Kind == KindEnrich {
		return sample.Source == "" || sample.Source == policy.Scope.Source
	}
	if policy.Scope.Space == GlobalSpace {
		return true
	}
	return sample.Space == policy.Scope.Space
}

// UnmarshalJSON 对 PreviewRequest 执行严格字段检查，同时保留字段原始类型。
func (r *PreviewRequest) UnmarshalJSON(data []byte) error {
	type alias PreviewRequest
	var decoded alias
	if err := decodeStrictJSONBytes(data, &decoded); err != nil {
		return err
	}
	*r = PreviewRequest(decoded)
	return nil
}

// UnmarshalJSON 对 PreviewDraft 中的任意动态字段值规范化数值类型。
func (d *PreviewDraft) UnmarshalJSON(data []byte) error {
	type alias PreviewDraft
	var decoded alias
	if err := decodeStrictJSONBytes(data, &decoded); err != nil {
		return err
	}
	*d = PreviewDraft(decoded)
	return nil
}

// UnmarshalJSON 规范化 HistorySample.Fields 中的数字类型。
func (h *HistorySample) UnmarshalJSON(data []byte) error {
	type alias HistorySample
	var decoded alias
	if err := decodeStrictJSONBytes(data, &decoded); err != nil {
		return err
	}
	if decoded.Fields != nil {
		if norm, ok := normalizeDecodedNumber(decoded.Fields).(map[string]any); ok {
			decoded.Fields = norm
		}
	}
	*h = HistorySample(decoded)
	return nil
}

// ensure json imported cleanly
var _ = json.Valid
