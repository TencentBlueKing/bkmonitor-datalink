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
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var templatePlaceholderPattern = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// ActionRank 返回四大处置动作的仲裁优先级，数值越小越优先：
// auto_close (1) > auto_heal (2) > create_ticket (3) > dispatch (4)。
func ActionRank(action ActionType) int {
	switch action {
	case ActionAutoClose:
		return 1
	case ActionAutoHeal:
		return 2
	case ActionCreateTicket:
		return 3
	case ActionDispatch:
		return 4
	default:
		return 99
	}
}

// CompareMatchedRules 按五级确定性仲裁比较两条命中规则，返回负数表示 left 优先于 right：
// 1. priority ASC
// 2. action priority (auto_close > auto_heal > create_ticket > dispatch)
// 3. updated_at DESC
// 4. policy_id ASC
// 5. rule_id ASC
func CompareMatchedRules(left, right MatchedHandleRule) int {
	if c := cmp.Compare(left.Priority, right.Priority); c != 0 {
		return c
	}
	if c := cmp.Compare(ActionRank(left.Action), ActionRank(right.Action)); c != 0 {
		return c
	}
	// updated_at DESC：更新更晚的策略优先。
	if !left.PolicyUpdatedAt.Equal(right.PolicyUpdatedAt) {
		if left.PolicyUpdatedAt.After(right.PolicyUpdatedAt) {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(left.PolicyID, right.PolicyID); c != 0 {
		return c
	}
	return cmp.Compare(left.RuleID, right.RuleID)
}

// Arbitrate 对所有命中的规则执行五级确定性仲裁，返回唯一胜出规则。
// 输入切片不会被原地修改。
func Arbitrate(rules []MatchedHandleRule) (MatchedHandleRule, bool) {
	if len(rules) == 0 {
		return MatchedHandleRule{}, false
	}
	candidates := slices.Clone(rules)
	slices.SortFunc(candidates, CompareMatchedRules)
	return candidates[0], true
}

// BuildExecuteKey 基于租户、告警 ID 和动作 ID 计算稳定 SHA-256 冻结键。
func BuildExecuteKey(tenantID, alertID, actionID string) string {
	sum := sha256.Sum256([]byte(tenantID + "\x00" + alertID + "\x00" + actionID))
	return hex.EncodeToString(sum[:])
}

// BuildDeliveryKey 按 (tenant, alert, action, scene, round, channel, recipient) 构建稳定送达键，
// 保障细粒度局部重试不重复发送已成功收件人。
func BuildDeliveryKey(tenantID, alertID, actionID, scene string, round int, channel, recipient string) string {
	raw := strings.Join([]string{
		tenantID, alertID, actionID, scene, strconv.Itoa(round), channel, recipient,
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// RenderTemplate 执行 Linkd 2.0 纯大括号变量替换 {{field}}，严禁 Jinja 脚本语句。
func RenderTemplate(tmpl string, lookup func(string) (any, bool)) (string, error) {
	if strings.Contains(tmpl, "{%") || strings.Contains(tmpl, "%}") {
		return "", fmt.Errorf("%w: template scripts are forbidden", ErrInvalidInput)
	}
	if tmpl == "" || !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}
	// 拒绝包含管道或调用语法的非法占位符。
	var invalidErr error
	result := templatePlaceholderPattern.ReplaceAllStringFunc(tmpl, func(match string) string {
		parts := templatePlaceholderPattern.FindStringSubmatch(match)
		if len(parts) < 2 {
			return ""
		}
		if lookup == nil {
			return ""
		}
		val, ok := lookup(parts[1])
		if !ok || val == nil {
			return ""
		}
		return fmt.Sprint(val)
	})
	if strings.Contains(result, "{{") || strings.Contains(result, "}}") {
		invalidErr = fmt.Errorf("%w: unsupported template expression", ErrInvalidInput)
	}
	if invalidErr != nil {
		return "", invalidErr
	}
	return result, nil
}

// RenderParams 按 AlertView 渲染步骤参数映射。
func RenderParams(params map[string]string, alert AlertView) (map[string]string, error) {
	if len(params) == 0 {
		return map[string]string{}, nil
	}
	rendered := make(map[string]string, len(params))
	for k, v := range params {
		val, err := RenderTemplate(v, alert.LookupField)
		if err != nil {
			return nil, fmt.Errorf("render param %q: %w", k, err)
		}
		rendered[k] = val
	}
	return rendered, nil
}
