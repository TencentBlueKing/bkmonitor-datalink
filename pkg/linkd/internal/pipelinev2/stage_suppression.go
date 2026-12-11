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
	"strconv"
	"time"

	"linkd/internal/domain"
	"linkd/internal/policyv2"
)

type suppressionDecision struct {
	matched    bool
	suppressed bool
	policyID   string
	ruleID     string
	count      int
	threshold  int
}

// evaluateSuppression 执行无活跃告警场景下的 Suppression v2 独占防抖评估。
// 按 updated_at DESC, id ASC 遍历启用且作用域匹配的 AlertSuppressionPolicy，
// 命中首条规则即独占结束：无论本次计数结果是 suppressed 还是 allow，均不再遍历后续规则或策略。
func (e *Engine) evaluateSuppression(
	ctx context.Context,
	event *domain.Event,
	primarySev string,
	now time.Time,
) (suppressionDecision, error) {
	snap, err := e.catalog.ListActiveReleases(ctx, event.BKTenantID, policyv2.KindSuppression)
	if err != nil {
		return suppressionDecision{}, fmt.Errorf("load suppression policies: %w", err)
	}

	candidates := make([]policyv2.Release, 0, len(snap.Releases))
	for _, rel := range snap.Releases {
		if rel.Deleted || rel.Spec == nil || !rel.Spec.Policy.Metadata.IsEnabled() {
			continue
		}
		if !matchSpaceScope(rel.Spec.Policy.Scope.Space, event.BKBizID) {
			continue
		}
		candidates = append(candidates, rel)
	}
	sortReleasesByUpdatedAtDescIDASC(candidates)

	targetInput := policyv2.TargetMatchInput{
		TenantID:   event.BKTenantID,
		Space:      strconv.FormatInt(event.BKBizID, 10),
		ModelID:    eventModelID(*event),
		InstanceID: eventModelInstID(*event),
	}

	for _, rel := range candidates {
		compiled, err := e.cache.getOrCompile(rel)
		if err != nil {
			return suppressionDecision{}, err
		}
		view := buildEventFieldView(event, primarySev, compiled.FieldBindings)

		for _, rule := range compiled.Rules {
			if !rule.Raw.IsEnabled() || rule.Suppression == nil {
				continue
			}
			schedState, _ := policyv2.EvaluateSchedule(ctx, event.BKTenantID, rule.Schedule, now, e.calendars)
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

			// 命中首条规则即独占防抖裁决，无论放行或抑制均立即结束策略遍历。
			res, err := e.windows.RecordDebounce(ctx, DebounceRequest{
				TenantID:      event.BKTenantID,
				SourceID:      event.EventSourceID,
				Fingerprint:   event.Fingerprint,
				PolicyID:      rel.ID,
				PolicyVersion: rel.Version,
				RuleID:        rule.Raw.ID,
				EventID:       event.EventID,
				At:            now,
				Window:        rule.Suppression.Window,
				Threshold:     rule.Suppression.Threshold,
			})
			if err != nil {
				return suppressionDecision{}, fmt.Errorf("record debounce window for policy %q: %w", rel.ID, err)
			}
			return suppressionDecision{
				matched:    true,
				suppressed: !res.Allowed,
				policyID:   rel.ID,
				ruleID:     rule.Raw.ID,
				count:      res.Count,
				threshold:  res.Threshold,
			}, nil
		}
	}

	return suppressionDecision{}, nil
}

func matchSpaceScope(policySpace string, bkBizID int64) bool {
	if policySpace == "" || policySpace == policyv2.GlobalSpace {
		return true
	}
	return policySpace == strconv.FormatInt(bkBizID, 10)
}
