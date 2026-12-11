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
	"fmt"
	"slices"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/policyv2"
)

type enrichStageOutcome struct {
	policyID      string
	policyVersion int64
}

// runEnrichStage 执行 Stage 1（Enrich v2）：查找同租户且 scope.source == event.EventSourceID 的启用
// AlertEnrichPolicy，按 cmdb -> normal 顺序执行丰富并覆写 Event 本体，填充 RawOverrides 与 EnrichTrace。
func (e *Engine) runEnrichStage(
	ctx context.Context,
	event *domain.Event,
	primarySev string,
	now time.Time,
) (enrichStageOutcome, error) {
	// 已经冻结过 Enrich 结果的事件保持不可变，绝不重复覆盖本体。
	if event.EnrichStatus != "" && event.EnrichStatus != domain.EnrichStatusPending {
		return enrichStageOutcome{
			policyID:      event.EnrichPolicyID,
			policyVersion: event.EnrichPolicyVersion,
		}, nil
	}

	rel, found, err := e.findEnrichPolicy(ctx, event.BKTenantID, event.EventSourceID)
	if err != nil {
		return enrichStageOutcome{}, fmt.Errorf("load enrich policy: %w", err)
	}
	enrichedAt := now.Round(0).UTC()

	if !found {
		event.EnrichStatus = domain.EnrichStatusSkipped
		event.EnrichedAt = &enrichedAt
		event.EnrichConfigDigest = "v2:enrich:none"
		event.EnrichTrace = &domain.EnrichTrace{
			PrimarySeverity: primarySev,
		}
		return enrichStageOutcome{}, nil
	}

	compiled, err := e.cache.getOrCompile(rel)
	if err != nil {
		return enrichStageOutcome{}, err
	}
	view := buildEventFieldView(event, primarySev, compiled.FieldBindings)
	enrichRes, err := policyv2.ExecuteEnrich(ctx, event.BKTenantID, compiled, view, e.cmdb)
	if err != nil {
		return enrichStageOutcome{}, fmt.Errorf("execute enrich policy %q: %w", rel.ID, err)
	}

	if err := applyEnrichResultToEvent(event, enrichRes); err != nil {
		return enrichStageOutcome{}, err
	}

	ruleStatuses := make([]domain.EnrichStatus, 0, len(enrichRes.Rules))
	ruleTraces := make([]domain.EnrichRuleTrace, 0, len(enrichRes.Rules))
	for _, rt := range enrichRes.Rules {
		status := mapEnrichStatus(rt.Status)
		ruleStatuses = append(ruleStatuses, status)

		changedPaths := make([]string, 0, len(rt.Patches))
		for _, p := range rt.Patches {
			if p.Changed {
				changedPaths = append(changedPaths, normalizeWritableEventPath(p.Path))
			}
		}
		steps := make([]domain.EnrichStepTrace, 0, len(rt.Steps))
		for _, st := range rt.Steps {
			stepTrace := domain.EnrichStepTrace{
				StepID: st.StepID,
				Type:   st.Type,
				Status: mapEnrichStatus(st.Status),
			}
			if st.Patch != nil {
				stepTrace.TargetPath = normalizeWritableEventPath(st.Patch.Path)
				stepTrace.Before = st.Patch.Before
				stepTrace.After = st.Patch.After
			}
			if stepTrace.Status == domain.EnrichStatusFailed {
				stepTrace.Error = st.Reason
			}
			steps = append(steps, stepTrace)
		}
		ruleTrace := domain.EnrichRuleTrace{
			RuleID:       rt.RuleID,
			Stage:        string(rt.Stage),
			Status:       status,
			ChangedPaths: changedPaths,
			Steps:        steps,
		}
		if status == domain.EnrichStatusFailed {
			ruleTrace.Error = rt.Reason
		}
		ruleTraces = append(ruleTraces, ruleTrace)
	}

	event.EnrichStatus = domain.AggregateEnrichStatus(ruleStatuses)
	event.EnrichedAt = &enrichedAt
	event.EnrichPolicyID = rel.ID
	event.EnrichPolicyVersion = rel.Version
	event.EnrichConfigDigest = enrichConfigDigest(rel)
	event.EnrichTrace = &domain.EnrichTrace{
		PrimarySeverity: primarySev,
		Rules:           ruleTraces,
	}

	return enrichStageOutcome{
		policyID:      rel.ID,
		policyVersion: rel.Version,
	}, nil
}

func (e *Engine) findEnrichPolicy(ctx context.Context, tenantID, sourceID string) (policyv2.Release, bool, error) {
	snap, err := e.catalog.ListActiveReleases(ctx, tenantID, policyv2.KindEnrich)
	if err != nil {
		return policyv2.Release{}, false, err
	}
	candidates := make([]policyv2.Release, 0, 1)
	for _, rel := range snap.Releases {
		if rel.Deleted || rel.Spec == nil || !rel.Spec.Policy.Metadata.IsEnabled() {
			continue
		}
		if rel.Spec.Policy.Scope.Source == sourceID {
			candidates = append(candidates, rel)
		}
	}
	if len(candidates) == 0 {
		return policyv2.Release{}, false, nil
	}
	sortReleasesByUpdatedAtDescIDASC(candidates)
	return candidates[0], true, nil
}

func mapEnrichStatus(s string) domain.EnrichStatus {
	switch s {
	case "succeeded":
		return domain.EnrichStatusSucceeded
	case "failed":
		return domain.EnrichStatusFailed
	case "partial":
		return domain.EnrichStatusPartial
	default:
		return domain.EnrichStatusSkipped
	}
}

func enrichConfigDigest(rel policyv2.Release) string {
	if rel.RequestDigest != "" && len(rel.RequestDigest) <= 128 {
		return rel.RequestDigest
	}
	if rel.Compiled != nil && rel.Compiled.Digest != "" && len(rel.Compiled.Digest) <= 128 {
		return rel.Compiled.Digest
	}
	return fmt.Sprintf("v2:enrich:%s:%d", rel.ID, rel.Version)
}

func sortReleasesByUpdatedAtDescIDASC(releases []policyv2.Release) {
	slices.SortFunc(releases, func(a, b policyv2.Release) int {
		ua := releaseUpdatedAt(a)
		ub := releaseUpdatedAt(b)
		if !ua.Equal(ub) {
			if ua.After(ub) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
}

func releaseUpdatedAt(rel policyv2.Release) time.Time {
	if rel.Spec != nil && !rel.Spec.UpdatedAt.IsZero() {
		return rel.Spec.UpdatedAt
	}
	return rel.CreatedAt
}
