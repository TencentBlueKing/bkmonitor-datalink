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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"linkd/internal/config"
	"linkd/internal/internaltoken"
)

// HTTPActionExecutor 通过 HTTP POST 对接 handle.action_executor.endpoint（本期为 KAC，后续为独立原子执行服务）。
// 强制执行请求超时、响应体最大字节上限与 Internal-Token JWT 签发，且不在错误中泄露凭据或原始响应正文。
type HTTPActionExecutor struct {
	provider         string
	endpoint         string
	timeout          time.Duration
	maxResponseBytes int64
	username         string
	tokens           *internaltoken.Toolkit
	client           *http.Client
}

// NewHTTPActionExecutor 基于 HandleActionExecutorConfig 构造 HTTP 外部原子动作执行器。
func NewHTTPActionExecutor(cfg config.HandleActionExecutorConfig, httpClient *http.Client) (*HTTPActionExecutor, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("handle action executor config: %w", err)
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, fmt.Errorf("handle action executor endpoint is required")
	}
	var tokens *internaltoken.Toolkit
	if strings.TrimSpace(cfg.JWT.SecretKey) != "" {
		tk, err := internaltoken.New(cfg.JWT.SecretKey, nil)
		if err != nil {
			return nil, fmt.Errorf("handle action executor jwt: %w", err)
		}
		tokens = tk
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.Timeout()}
	}
	return &HTTPActionExecutor{
		provider:         cfg.Provider,
		endpoint:         cfg.Endpoint,
		timeout:          cfg.Timeout(),
		maxResponseBytes: cfg.MaxResponseBytes,
		username:         cfg.JWT.Username,
		tokens:           tokens,
		client:           httpClient,
	}, nil
}

// Execute 发送单步外部原子动作请求并返回四态标准化响应。
// 网络超时或 5xx 服务端异常统一映射为 OutcomeUnknown 并返回错误，提示调用方先核查而非盲目重发。
func (e *HTTPActionExecutor) Execute(ctx context.Context, req ActionExecuteRequest) (ActionExecuteResponse, error) {
	if strings.TrimSpace(req.BKTenantID) == "" || strings.TrimSpace(req.AlertID) == "" || req.Capability == "" {
		return ActionExecuteResponse{}, ErrInvalidInput
	}
	if req.Provider == "" {
		req.Provider = e.provider
	}
	if req.TimeoutMS <= 0 {
		req.TimeoutMS = e.timeout.Milliseconds()
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return ActionExecuteResponse{}, fmt.Errorf("marshal action execute request: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, e.endpoint, bytes.NewReader(payload)) //nolint:gosec // G704: endpoint 来自静态启动配置并已通过 http/https 校验，非外部请求入参可控。
	if err != nil {
		return ActionExecuteResponse{}, fmt.Errorf("build action execute request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Bk-Tenant-Id", req.BKTenantID)
	if e.tokens != nil {
		headerVal, signErr := e.tokens.Sign(e.username)
		if signErr != nil {
			return ActionExecuteResponse{}, fmt.Errorf("sign action executor token: %w", signErr)
		}
		httpReq.Header.Set(internaltoken.HeaderName, headerVal)
	}

	resp, err := e.client.Do(httpReq) //nolint:gosec // G704: 目标地址来自静态配置的受信任外部原子动作执行器端点。
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || callCtx.Err() != nil {
			return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "action executor timeout"}, fmt.Errorf("action executor timeout: %w", err)
		}
		return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "action executor transport error"}, fmt.Errorf("action executor transport failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// 多读 1 字节以检测响应体是否超过配置硬上限。
	body, err := io.ReadAll(io.LimitReader(resp.Body, e.maxResponseBytes+1))
	if err != nil {
		return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "read response failed"}, fmt.Errorf("read action executor response: %w", err)
	}
	if int64(len(body)) > e.maxResponseBytes {
		return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "response exceeds limit"}, ErrResponseTooLarge
	}

	if resp.StatusCode >= 500 {
		return ActionExecuteResponse{
			Outcome:   OutcomeUnknown,
			ErrorCode: fmt.Sprintf("HTTP_%d", resp.StatusCode),
			Reason:    fmt.Sprintf("action executor server status %d", resp.StatusCode),
		}, fmt.Errorf("action executor returned HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		var parsed ActionExecuteResponse
		if json.Unmarshal(body, &parsed) == nil && (parsed.Reason != "" || parsed.ErrorCode != "") {
			if parsed.Outcome == "" {
				parsed.Outcome = OutcomeRejected
			}
			return parsed, nil
		}
		return ActionExecuteResponse{
			Outcome:   OutcomeRejected,
			ErrorCode: fmt.Sprintf("HTTP_%d", resp.StatusCode),
			Reason:    fmt.Sprintf("action executor rejected request with HTTP %d", resp.StatusCode),
		}, nil
	}

	var out ActionExecuteResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "invalid response json"}, fmt.Errorf("decode action executor response: %w", err)
	}
	switch out.Outcome {
	case OutcomeSucceeded, OutcomeAccepted, OutcomeRejected, OutcomeUnknown:
	default:
		return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "invalid outcome"}, fmt.Errorf("action executor returned invalid outcome %q", out.Outcome)
	}
	return out, nil
}

// Send submits a persisted Handle notification to the same KAC executor.
// ResolveAssignees lets KAC expand tenant-scoped group, duty and department selectors.
func (e *HTTPActionExecutor) ResolveAssignees(ctx context.Context, tenantID, alertID string, selector AssigneeSelector, _ time.Time) ([]string, error) {
	if len(selector.Groups)+len(selector.DutyGroups)+len(selector.Departments) == 0 {
		return mergeUniqueStrings(nil, selector.Users), nil
	}
	payload, err := json.Marshal(selector)
	if err != nil {
		return nil, err
	}
	result, err := e.Execute(ctx, ActionExecuteRequest{
		BKTenantID: tenantID, AlertID: alertID, Capability: CapabilityResolveAssignees,
		OperationID: "resolve_assignees", Params: map[string]string{"selector": string(payload)},
	})
	if err != nil {
		return nil, err
	}
	users, ok := result.AnalysisResult["users"].([]any)
	if result.Outcome != OutcomeSucceeded || !ok {
		return nil, fmt.Errorf("KAC assignee resolution failed for alert %q", alertID)
	}
	resolved := make([]string, 0, len(users))
	for _, item := range users {
		username, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("KAC assignee resolution returned a non-string username")
		}
		resolved = append(resolved, username)
	}
	return mergeUniqueStrings(selector.Users, resolved), nil
}

func (e *HTTPActionExecutor) Send(ctx context.Context, msg NotifyMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	response, err := e.Execute(ctx, ActionExecuteRequest{
		BKTenantID: msg.BKTenantID, AlertID: msg.AlertID, ActionID: msg.ActionID,
		OperationID: msg.DeliveryKey, Capability: CapabilityNotifyDisposition,
		Params: map[string]string{"notification": string(payload)},
	})
	if err != nil {
		return err
	}
	if response.Outcome != OutcomeSucceeded {
		return fmt.Errorf("notification submission outcome: %s", response.Outcome)
	}
	return nil
}

var _ ActionExecutor = (*HTTPActionExecutor)(nil)
var _ Notifier = (*HTTPActionExecutor)(nil)
